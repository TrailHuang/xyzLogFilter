package main

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/xuri/excelize/v2"
)

type Config struct {
	InputDir     string
	XlsxPath     string
	OutputDir    string
	StartTime    time.Time
	EndTime      time.Time
	WorkerCount  int
	StartTimeStr string
	EndTimeStr   string
}

type LogRecord struct {
	Time     string
	Field1   string
	Phone    string
	Field3   string
	Domain   string
	Line     string
	FileName string
}

type Result struct {
	PhoneMatchAll []LogRecord
	PhoneMatchXyz []LogRecord
	AllXyzDomain  []LogRecord
}

type FileTask struct {
	FilePath string
}

func main() {
	cfg := parseFlags()
	if err := validateConfig(cfg); err != nil {
		fmt.Printf("配置验证失败: %v\n", err)
		os.Exit(1)
	}

	phoneSet, err := readPhoneNumbersFromXlsx(cfg.XlsxPath)
	if err != nil {
		fmt.Printf("读取xlsx文件失败: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("从xlsx中读取到 %d 个手机号\n", len(phoneSet))

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	fileChan := make(chan FileTask, 100)
	resultChan := make(chan Result, 100)

	var wg sync.WaitGroup
	wg.Add(cfg.WorkerCount)
	for i := 0; i < cfg.WorkerCount; i++ {
		go worker(ctx, &wg, fileChan, resultChan, phoneSet)
	}

	var scannerWg sync.WaitGroup
	scannerWg.Add(1)
	go func() {
		defer scannerWg.Done()
		scanFiles(ctx, cfg, fileChan)
	}()

	go func() {
		scannerWg.Wait()
		close(fileChan)
	}()

	go func() {
		wg.Wait()
		close(resultChan)
	}()

	finalResult := mergeResults(resultChan)

	if err := writeResults(cfg, finalResult); err != nil {
		fmt.Printf("写入结果失败: %v\n", err)
		os.Exit(1)
	}

	fmt.Println("处理完成!")
	fmt.Printf("手机号匹配的所有话单: %d 条\n", len(finalResult.PhoneMatchAll))
	fmt.Printf("手机号匹配且域名.xyz结尾的话单: %d 条\n", len(finalResult.PhoneMatchXyz))
	fmt.Printf("所有域名.xyz结尾的话单: %d 条\n", len(finalResult.AllXyzDomain))
}

func parseFlags() *Config {
	cfg := &Config{}
	flag.StringVar(&cfg.InputDir, "input", ".", "输入目录路径")
	flag.StringVar(&cfg.XlsxPath, "xlsx", "", "xlsx文件路径")
	flag.StringVar(&cfg.OutputDir, "output", ".", "输出目录路径")
	flag.StringVar(&cfg.StartTimeStr, "start", "", "开始时间 (格式: 20060102)")
	flag.StringVar(&cfg.EndTimeStr, "end", "", "结束时间 (格式: 20060102)")
	flag.IntVar(&cfg.WorkerCount, "workers", 4, "工作协程数量")
	flag.Parse()
	return cfg
}

func validateConfig(cfg *Config) error {
	if cfg.XlsxPath == "" {
		return fmt.Errorf("必须指定xlsx文件路径")
	}
	if _, err := os.Stat(cfg.XlsxPath); os.IsNotExist(err) {
		return fmt.Errorf("xlsx文件不存在: %s", cfg.XlsxPath)
	}
	if _, err := os.Stat(cfg.InputDir); os.IsNotExist(err) {
		return fmt.Errorf("输入目录不存在: %s", cfg.InputDir)
	}

	var err error
	if cfg.StartTimeStr != "" {
		cfg.StartTime, err = time.Parse("20060102", cfg.StartTimeStr)
		if err != nil {
			return fmt.Errorf("开始时间格式错误: %v", err)
		}
	} else {
		cfg.StartTime = time.Time{}
	}

	if cfg.EndTimeStr != "" {
		cfg.EndTime, err = time.Parse("20060102", cfg.EndTimeStr)
		if err != nil {
			return fmt.Errorf("结束时间格式错误: %v", err)
		}
		cfg.EndTime = cfg.EndTime.Add(24*time.Hour - time.Second)
	} else {
		cfg.EndTime = time.Now().Add(24 * time.Hour * 365 * 10)
	}

	if cfg.WorkerCount < 1 {
		return fmt.Errorf("工作协程数量必须大于0")
	}

	return nil
}

func readPhoneNumbersFromXlsx(xlsxPath string) (map[string]struct{}, error) {
	f, err := excelize.OpenFile(xlsxPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	sheetName := f.GetSheetName(0)
	rows, err := f.GetRows(sheetName)
	if err != nil {
		return nil, err
	}

	phoneSet := make(map[string]struct{})
	for i, row := range rows {
		if len(row) == 0 {
			continue
		}
		phone := strings.TrimSpace(row[0])
		if phone == "" || phone == "号码" {
			if i == 0 {
				continue
			}
			continue
		}
		phoneWith86 := "86" + phone
		phoneSet[phoneWith86] = struct{}{}
	}

	return phoneSet, nil
}

var timeRegex = regexp.MustCompile(`(\d{14})`)

func extractTimeFromFileName(fileName string) (time.Time, error) {
	matches := timeRegex.FindStringSubmatch(fileName)
	if len(matches) < 2 {
		return time.Time{}, fmt.Errorf("无法从文件名提取时间: %s", fileName)
	}
	return time.Parse("20060102150405", matches[1])
}

func scanFiles(ctx context.Context, cfg *Config, fileChan chan<- FileTask) {
	filepath.Walk(cfg.InputDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if info.IsDir() {
			return nil
		}
		if !strings.HasSuffix(strings.ToLower(path), ".tar.gz") {
			return nil
		}

		fileTime, err := extractTimeFromFileName(info.Name())
		if err != nil {
			fmt.Printf("跳过文件(无法解析时间): %s\n", path)
			return nil
		}

		if fileTime.Before(cfg.StartTime) || fileTime.After(cfg.EndTime) {
			return nil
		}

		select {
		case fileChan <- FileTask{FilePath: path}:
		case <-ctx.Done():
			return ctx.Err()
		}
		return nil
	})
}

func worker(ctx context.Context, wg *sync.WaitGroup, fileChan <-chan FileTask, resultChan chan<- Result, phoneSet map[string]struct{}) {
	defer wg.Done()

	for task := range fileChan {
		select {
		case <-ctx.Done():
			return
		default:
		}

		result, err := processFile(task.FilePath, phoneSet)
		if err != nil {
			fmt.Printf("处理文件失败 %s: %v\n", task.FilePath, err)
			continue
		}

		select {
		case resultChan <- result:
		case <-ctx.Done():
			return
		}
	}
}

func processFile(filePath string, phoneSet map[string]struct{}) (Result, error) {
	var result Result

	f, err := os.Open(filePath)
	if err != nil {
		return result, err
	}
	defer f.Close()

	gzReader, err := gzip.NewReader(f)
	if err != nil {
		return result, err
	}
	defer gzReader.Close()

	tarReader := tar.NewReader(gzReader)

	for {
		header, err := tarReader.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return result, err
		}

		if header.Typeflag != tar.TypeReg {
			continue
		}

		if !strings.HasSuffix(strings.ToLower(header.Name), ".txt") {
			continue
		}

		content, err := io.ReadAll(tarReader)
		if err != nil {
			return result, err
		}

		lines := strings.Split(string(content), "\n")
		for _, line := range lines {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}

			record := parseLogLine(line, filepath.Base(filePath))
			if record == nil {
				continue
			}

			_, phoneMatch := phoneSet[record.Phone]
			isXyzDomain := strings.HasSuffix(strings.ToLower(record.Domain), ".xyz")

			if phoneMatch {
				result.PhoneMatchAll = append(result.PhoneMatchAll, *record)
				if isXyzDomain {
					result.PhoneMatchXyz = append(result.PhoneMatchXyz, *record)
				}
			}

			if isXyzDomain {
				result.AllXyzDomain = append(result.AllXyzDomain, *record)
			}
		}
	}

	return result, nil
}

func parseLogLine(line, fileName string) *LogRecord {
	parts := strings.Split(line, "|")
	if len(parts) < 5 {
		return nil
	}

	record := &LogRecord{
		Time:     strings.TrimSpace(parts[0]),
		Field1:   strings.TrimSpace(parts[1]),
		Phone:    strings.TrimSpace(parts[2]),
		Field3:   strings.TrimSpace(parts[3]),
		Domain:   strings.TrimSpace(parts[4]),
		Line:     line,
		FileName: fileName,
	}

	return record
}

func mergeResults(resultChan <-chan Result) Result {
	var final Result
	for r := range resultChan {
		final.PhoneMatchAll = append(final.PhoneMatchAll, r.PhoneMatchAll...)
		final.PhoneMatchXyz = append(final.PhoneMatchXyz, r.PhoneMatchXyz...)
		final.AllXyzDomain = append(final.AllXyzDomain, r.AllXyzDomain...)
	}
	return final
}

func writeResults(cfg *Config, result Result) error {
	if err := os.MkdirAll(cfg.OutputDir, 0755); err != nil {
		return err
	}

	if err := writeRecordsToFile(filepath.Join(cfg.OutputDir, "phone_match_all.txt"), result.PhoneMatchAll); err != nil {
		return err
	}

	if err := writeRecordsToFile(filepath.Join(cfg.OutputDir, "phone_match_xyz.txt"), result.PhoneMatchXyz); err != nil {
		return err
	}

	if err := writeRecordsToFile(filepath.Join(cfg.OutputDir, "all_xyz_domain.txt"), result.AllXyzDomain); err != nil {
		return err
	}

	return nil
}

func writeRecordsToFile(filePath string, records []LogRecord) error {
	f, err := os.Create(filePath)
	if err != nil {
		return err
	}
	defer f.Close()

	for _, record := range records {
		if _, err := f.WriteString(record.Line + "\n"); err != nil {
			return err
		}
	}
	return nil
}
