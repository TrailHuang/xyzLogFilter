package main

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/xuri/excelize/v2"
)

// SafeWriter provides thread-safe writing to a file using bufio.Writer
type SafeWriter struct {
	file *os.File
	w    *bufio.Writer
	m    sync.Mutex
}

func NewSafeWriter(path string) (*SafeWriter, error) {
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	return &SafeWriter{
		file: f,
		w:    bufio.NewWriter(f),
	}, nil
}

func (sw *SafeWriter) WriteLine(line string) {
	sw.m.Lock()
	sw.w.WriteString(line + "\n")
	sw.m.Unlock()
}

func (sw *SafeWriter) Close() {
	sw.m.Lock()
	defer sw.m.Unlock()
	sw.w.Flush()
	sw.file.Close()
}

func loadPhoneNumbers(excelPath string) (map[string]bool, error) {
	phones := make(map[string]bool)
	f, err := excelize.OpenFile(excelPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	// 假设数据在第一个 Sheet 中
	sheetName := f.GetSheetName(0)
	rows, err := f.GetRows(sheetName)
	if err != nil {
		return nil, err
	}

	for i, row := range rows {
		if i == 0 {
			continue // 跳过首行（表头）
		}
		if len(row) > 0 {
			phone := strings.TrimSpace(row[0])
			if phone != "" {
				// 匹配日志中带86的格式
				phones["86"+phone] = true
			}
		}
	}
	return phones, nil
}

// 提取文件名中的时间部分，例如：0x01+0x03a0...+20260406091917744096(1).tar.gz
// 正则匹配连续的 14 位数字 (如: 20260406091917)
var timeRegex = regexp.MustCompile(`(\d{14})`)

func parseTimeFromFilename(filename string) (time.Time, error) {
	matches := timeRegex.FindStringSubmatch(filename)
	if len(matches) < 2 {
		return time.Time{}, fmt.Errorf("no timestamp found in filename")
	}
	return time.Parse("20060102150405", matches[1])
}

func processFile(path string, targetPhones map[string]bool, out1, out2, out3 *SafeWriter) {
	f, err := os.Open(path)
	if err != nil {
		log.Printf("无法打开文件 %s: %v", path, err)
		return
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		log.Printf("无法创建 gzip reader %s: %v", path, err)
		return
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			log.Printf("读取 tar 错误 %s: %v", path, err)
			break
		}

		if header.Typeflag == tar.TypeReg && strings.HasSuffix(header.Name, ".txt") {
			scanner := bufio.NewScanner(tr)
			// 增加 scanner 的缓冲区以防止单行过长
			buf := make([]byte, 0, 64*1024)
			scanner.Buffer(buf, 1024*1024)

			for scanner.Scan() {
				line := scanner.Text()
				parts := strings.Split(line, "|")
				if len(parts) >= 5 {
					phone := parts[2]
					domain := strings.TrimSpace(parts[4])

					isTargetPhone := targetPhones[phone]
					isXyzDomain := strings.HasSuffix(domain, ".xyz")

					if isTargetPhone {
						out1.WriteLine(line)
						if isXyzDomain {
							out2.WriteLine(line)
						}
					}
					if isXyzDomain {
						out3.WriteLine(line)
					}
				}
			}
			if err := scanner.Err(); err != nil {
				log.Printf("读取文件 %s 时出错 (tar %s): %v", header.Name, path, err)
			}
		}
	}
}

func main() {
	excelPath := flag.String("excel", "输出终端号码.xlsx", "手机号码的 Excel 文件路径")
	logDir := flag.String("dir", ".", "包含 tar.gz 日志的目录")
	startTimeStr := flag.String("start", "", "开始时间 (格式: 20060102150405)")
	endTimeStr := flag.String("end", "", "结束时间 (格式: 20060102150405)")
	workers := flag.Int("workers", 10, "并发处理的协程数")
	flag.Parse()

	var startTime, endTime time.Time
	var err error
	if *startTimeStr != "" {
		startTime, err = time.Parse("20060102150405", *startTimeStr)
		if err != nil {
			log.Fatalf("开始时间格式无效: %v", err)
		}
	}
	if *endTimeStr != "" {
		endTime, err = time.Parse("20060102150405", *endTimeStr)
		if err != nil {
			log.Fatalf("结束时间格式无效: %v", err)
		}
	}

	log.Println("正在加载目标手机号码...")
	targetPhones, err := loadPhoneNumbers(*excelPath)
	if err != nil {
		log.Fatalf("加载 Excel 失败: %v", err)
	}
	log.Printf("共加载了 %d 个目标手机号码", len(targetPhones))

	out1, err := NewSafeWriter("output_target_phones.txt")
	if err != nil {
		log.Fatal(err)
	}
	defer out1.Close()

	out2, err := NewSafeWriter("output_target_phones_xyz.txt")
	if err != nil {
		log.Fatal(err)
	}
	defer out2.Close()

	out3, err := NewSafeWriter("output_all_xyz.txt")
	if err != nil {
		log.Fatal(err)
	}
	defer out3.Close()

	jobs := make(chan string, 100)
	var wg sync.WaitGroup

	// 启动 Worker 协程池
	for i := 0; i < *workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for path := range jobs {
				processFile(path, targetPhones, out1, out2, out3)
			}
		}()
	}

	// 扫描协程：遍历目录并将文件发送到 jobs channel
	log.Printf("正在扫描目录 %s 中的日志文件...", *logDir)
	fileCount := 0
	err = filepath.Walk(*logDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() && strings.HasSuffix(info.Name(), ".tar.gz") {
			// 如果指定了时间范围，解析文件名中的时间并过滤
			if !startTime.IsZero() || !endTime.IsZero() {
				fileTime, err := parseTimeFromFilename(info.Name())
				if err == nil {
					if (!startTime.IsZero() && fileTime.Before(startTime)) || (!endTime.IsZero() && fileTime.After(endTime)) {
						return nil // 跳过不在时间范围内的文件
					}
				}
			}
			jobs <- path
			fileCount++
		}
		return nil
	})

	if err != nil {
		log.Printf("遍历目录时发生错误: %v", err)
	}

	// 关闭 jobs channel，等待所有 worker 完成
	close(jobs)
	wg.Wait()
	log.Printf("处理完成！共处理了 %d 个压缩包文件", fileCount)
	log.Println("结果已输出至:")
	log.Println(" - output_target_phones.txt (目标手机号所有话单)")
	log.Println(" - output_target_phones_xyz.txt (目标手机号且域名为.xyz的话单)")
	log.Println(" - output_all_xyz.txt (所有域名为.xyz的话单)")
}
