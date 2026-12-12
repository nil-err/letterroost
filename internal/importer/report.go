package importer

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ImportReport captures the complete verification accounting and breakdown of a Thunderbird import run.
type ImportReport struct {
	StartedAt           time.Time                 `json:"started_at"`
	CompletedAt         time.Time                 `json:"completed_at"`
	SourceDir           string                    `json:"source_dir"`
	DataDir             string                    `json:"data_dir"`
	DryRun              bool                      `json:"dry_run"`
	FilesScanned        int                       `json:"files_scanned"`
	SourceMessages      int                       `json:"source_messages"`
	NewlyArchived       int                       `json:"newly_archived"`
	CrossFolderLinked   int                       `json:"cross_folder_linked"`
	DuplicatesSkipped   int                       `json:"duplicates_skipped"`
	OrphanBackfilled    int                       `json:"orphan_backfilled"`
	ParseWarnings       int                       `json:"parse_warnings"`
	EstimatedTotalBytes int64                     `json:"estimated_total_bytes"`
	Verified            bool                      `json:"verified"`
	AccountMonthly      map[string]map[string]int `json:"account_monthly"`
	FolderStats         map[string]*FolderStat    `json:"folder_stats"`
	DirectoryMappings   []DirectoryMappingPreview `json:"directory_mappings"`
	WarningSamples      []WarningSample           `json:"warning_samples,omitempty"`
}

// FolderStat summarizes Pass 2 collection/folder link activity.
type FolderStat struct {
	FolderPath        string `json:"folder_path"`
	SourceMessages    int    `json:"source_messages"`
	CrossFolderLinked int    `json:"cross_folder_linked"`
	OrphanBackfilled  int    `json:"orphan_backfilled"`
	DuplicatesSkipped int    `json:"duplicates_skipped"`
}

// DirectoryMappingPreview documents how each discovered source mbox file maps into LetterRoost.
type DirectoryMappingPreview struct {
	Pass          int    `json:"pass"`
	SourceRelPath string `json:"source_rel_path"`
	TargetSummary string `json:"target_summary"`
	MessageCount  int    `json:"message_count"`
}

// WarningSample records a non-fatal malformed message warning (never silently dropped).
type WarningSample struct {
	SourceFile string `json:"source_file"`
	Index      int    `json:"index"`
	Subject    string `json:"subject,omitempty"`
	Warning    string `json:"warning"`
}

// Finalize computes the reconciliation invariant:
// SourceMessages == NewlyArchived + CrossFolderLinked + DuplicatesSkipped.
func (r *ImportReport) Finalize() {
	r.CompletedAt = time.Now().UTC()
	r.Verified = r.SourceMessages == (r.NewlyArchived + r.CrossFolderLinked + r.DuplicatesSkipped)
}

// WriteJSON persists the report as formatted JSON.
func (r *ImportReport) WriteJSON(outPath string) error {
	if err := os.MkdirAll(filepath.Dir(outPath), 0o750); err != nil {
		return fmt.Errorf("create report json dir: %w", err)
	}
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal report json: %w", err)
	}
	b = append(b, '\n')
	return os.WriteFile(outPath, b, 0o640)
}

// FormatMarkdown renders a human-readable Markdown verification report.
func (r *ImportReport) FormatMarkdown() string {
	var b strings.Builder
	mode := "正式导入（LIVE）"
	if r.DryRun {
		mode = "预检模式（DRY-RUN）"
	}
	status := "PASS"
	if !r.Verified {
		status = "FAIL"
	}

	b.WriteString("# LetterRoost Thunderbird mbox 迁移核验报告\n\n")
	fmt.Fprintf(&b, "- 模式：**%s**\n", mode)
	fmt.Fprintf(&b, "- 源目录：`%s`\n", r.SourceDir)
	fmt.Fprintf(&b, "- 数据目录：`%s`\n", r.DataDir)
	fmt.Fprintf(&b, "- 核验等式（`源封数 == 新归档 + 跨夹去重关联 + 重复跳过`）：**%s**（`%d == %d + %d + %d`）\n\n",
		status, r.SourceMessages, r.NewlyArchived, r.CrossFolderLinked, r.DuplicatesSkipped)

	b.WriteString("## 1. 总览统计\n\n")
	b.WriteString("| 指标 | 数值 |\n|---|---:|\n")
	fmt.Fprintf(&b, "| 扫描 mbox 文件数 | %d |\n", r.FilesScanned)
	fmt.Fprintf(&b, "| 源邮件总封数 | %d |\n", r.SourceMessages)
	fmt.Fprintf(&b, "| 新归档封数（含 Pass 2 补档 %d） | %d |\n", r.OrphanBackfilled, r.NewlyArchived)
	fmt.Fprintf(&b, "| Pass 2 跨夹去重关联封数 | %d |\n", r.CrossFolderLinked)
	fmt.Fprintf(&b, "| 重复跳过封数 | %d |\n", r.DuplicatesSkipped)
	fmt.Fprintf(&b, "| 畸形解析告警数（0 静默丢弃，原件已保留） | %d |\n", r.ParseWarnings)
	fmt.Fprintf(&b, "| 预计/实测原件总字节 | %d |\n\n", r.EstimatedTotalBytes)

	b.WriteString("## 2. 各账号按月新归档统计\n\n")
	if len(r.AccountMonthly) == 0 {
		b.WriteString("（本次无新归档记录）\n\n")
	} else {
		b.WriteString("| 账号 | 月份 | 封数 |\n|---|---|---:|\n")
		accounts := make([]string, 0, len(r.AccountMonthly))
		for acc := range r.AccountMonthly {
			accounts = append(accounts, acc)
		}
		sort.Strings(accounts)
		for _, acc := range accounts {
			months := make([]string, 0, len(r.AccountMonthly[acc]))
			for ym := range r.AccountMonthly[acc] {
				months = append(months, ym)
			}
			sort.Strings(months)
			for _, ym := range months {
				fmt.Fprintf(&b, "| `%s` | `%s` | %d |\n", acc, ym, r.AccountMonthly[acc][ym])
			}
		}
		b.WriteString("\n")
	}

	b.WriteString("## 3. Pass 2 处理文件夹与分类夹统计\n\n")
	if len(r.FolderStats) == 0 {
		b.WriteString("（无 Pass 2 分类文件夹）\n\n")
	} else {
		b.WriteString("| 文件夹路径 | 源封数 | 去重关联 | 孤立补档 | 重复跳过 |\n|---|---:|---:|---:|---:|\n")
		paths := make([]string, 0, len(r.FolderStats))
		for p := range r.FolderStats {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		for _, p := range paths {
			st := r.FolderStats[p]
			fmt.Fprintf(&b, "| `%s` | %d | %d | %d | %d |\n",
				st.FolderPath, st.SourceMessages, st.CrossFolderLinked, st.OrphanBackfilled, st.DuplicatesSkipped)
		}
		b.WriteString("\n")
	}

	b.WriteString("## 4. 目录映射预览\n\n")
	if len(r.DirectoryMappings) > 0 {
		b.WriteString("| Pass | 源相对路径 | 目标映射 | 封数 |\n|---:|---|---|---:|\n")
		for _, dm := range r.DirectoryMappings {
			fmt.Fprintf(&b, "| %d | `%s` | `%s` | %d |\n", dm.Pass, dm.SourceRelPath, dm.TargetSummary, dm.MessageCount)
		}
		b.WriteString("\n")
	}

	if len(r.WarningSamples) > 0 {
		b.WriteString("## 5. 解析告警抽样（原件均完整保留）\n\n")
		for _, ws := range r.WarningSamples {
			fmt.Fprintf(&b, "- `%s` #%d（Subject: %q）：%s\n", ws.SourceFile, ws.Index, ws.Subject, ws.Warning)
		}
		b.WriteString("\n")
	}

	return b.String()
}

// WriteMarkdown writes the Markdown verification report to outPath.
func (r *ImportReport) WriteMarkdown(outPath string) error {
	if err := os.MkdirAll(filepath.Dir(outPath), 0o750); err != nil {
		return fmt.Errorf("create report md dir: %w", err)
	}
	return os.WriteFile(outPath, []byte(r.FormatMarkdown()), 0o640)
}
