package importer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nil-err/letterroost/internal/db"
	"github.com/nil-err/letterroost/internal/storage"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/transform"
)

func mustWriteFile(t *testing.T, p string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o750); err != nil {
		t.Fatalf("mkdir %s: %v", p, err)
	}
	if err := os.WriteFile(p, data, 0o640); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
}

func mustEncodeGBK(t *testing.T, s string) []byte {
	t.Helper()
	b, _, err := transform.Bytes(simplifiedchinese.GB18030.NewEncoder(), []byte(s))
	if err != nil {
		t.Fatalf("encodeGBK: %v", err)
	}
	return b
}

func TestMboxReaderBoundariesUnescapingAndLargeStream(t *testing.T) {
	mboxData := strings.Join([]string{
		"From - Tue Dec  8 07:30:00 2026",
		"Message-ID: <m1@example.com>",
		"From: alice@example.com",
		"Subject: First",
		"",
		"Hello line 1",
		">From the desk of Alice",
		">>From nested quote",
		"From non-separator sentence in body",
		"",
		"From bob@example.com Wed Dec  9 08:00:00 2026",
		"Message-ID: <m2@example.com>",
		"From: bob@example.com",
		"Subject: Second",
		"",
		"Second body.",
		"",
	}, "\n")

	mr := NewMboxReader(strings.NewReader(mboxData))

	r1, ts1, err := mr.NextMessage()
	if err != nil {
		t.Fatalf("NextMessage 1: %v", err)
	}
	if ts1.Year() != 2026 || ts1.Month() != 12 || ts1.Day() != 8 {
		t.Fatalf("unexpected envelope ts1: %v", ts1)
	}
	b1, err := io.ReadAll(r1)
	if err != nil {
		t.Fatalf("read msg 1: %v", err)
	}
	s1 := string(b1)
	if !strings.Contains(s1, "\nFrom the desk of Alice\n") {
		t.Fatalf("expected >From unescaped to From, got:\n%s", s1)
	}
	if !strings.Contains(s1, "\n>From nested quote\n") {
		t.Fatalf("expected >>From unescaped to >From, got:\n%s", s1)
	}
	if !strings.Contains(s1, "From non-separator sentence in body") {
		t.Fatalf("non-separator From line was wrongly split:\n%s", s1)
	}

	r2, ts2, err := mr.NextMessage()
	if err != nil {
		t.Fatalf("NextMessage 2: %v", err)
	}
	if ts2.Year() != 2026 || ts2.Day() != 9 {
		t.Fatalf("unexpected envelope ts2: %v", ts2)
	}
	b2, err := io.ReadAll(r2)
	if err != nil {
		t.Fatalf("read msg 2: %v", err)
	}
	if !strings.Contains(string(b2), "Second body.") {
		t.Fatalf("unexpected msg 2:\n%s", string(b2))
	}

	if _, _, err := mr.NextMessage(); err != io.EOF {
		t.Fatalf("expected io.EOF, got %v", err)
	}

	// Verify mid-file vs standalone single-message mbox produces byte-identical output.
	standaloneM2 := strings.Join([]string{
		"From bob@example.com Wed Dec  9 08:00:00 2026",
		"Message-ID: <m2@example.com>",
		"From: bob@example.com",
		"Subject: Second",
		"",
		"Second body.",
		"",
	}, "\n")
	mrSingle := NewMboxReader(strings.NewReader(standaloneM2))
	rs, _, err := mrSingle.NextMessage()
	if err != nil {
		t.Fatalf("standalone NextMessage: %v", err)
	}
	bs, err := io.ReadAll(rs)
	if err != nil {
		t.Fatalf("read standalone: %v", err)
	}
	if !bytes.Equal(b2, bs) {
		t.Fatalf("framing mismatch between multi-msg and standalone mbox:\nmulti=%q\nsingle=%q", string(b2), string(bs))
	}

	// Streaming multi-MB attachment test (ensures zero OOM and no bufio.Scanner 64KB token limit).
	var largeBuf bytes.Buffer
	largeBuf.WriteString("From - Tue Dec  8 09:00:00 2026\n")
	largeBuf.WriteString("From: big@example.com\nSubject: Large Attachment\n\n")
	// Write a 200KB single line + 4MB total payload.
	largeLine := strings.Repeat("A", 200*1024) + "\n"
	for i := 0; i < 20; i++ {
		largeBuf.WriteString(largeLine)
	}
	mrLarge := NewMboxReader(&largeBuf)
	rl, _, err := mrLarge.NextMessage()
	if err != nil {
		t.Fatalf("large NextMessage: %v", err)
	}
	n, err := io.Copy(io.Discard, rl)
	if err != nil {
		t.Fatalf("stream large msg: %v", err)
	}
	wantMin := int64(20 * len(largeLine))
	if n < wantMin {
		t.Fatalf("large message truncated: got %d bytes, want >= %d", n, wantMin)
	}
}

func TestEndToEndThunderbirdMigration(t *testing.T) {
	ctx := context.Background()
	srcDir := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "mailhub-data")
	reportDir := t.TempDir()

	// Helper to format one mbox message block.
	mboxEntry := func(envelope string, raw []byte) []byte {
		var b bytes.Buffer
		b.WriteString(envelope)
		b.WriteString("\n")
		b.Write(raw)
		if !bytes.HasSuffix(raw, []byte("\n")) {
			b.WriteString("\n")
		}
		b.WriteString("\n")
		return b.Bytes()
	}

	// 1) WorkMail 2024-05 (with >From escape; also duplicated into Collect).
	msgWork := []byte(strings.Join([]string{
		"Message-ID: <work-2024-01@corp.test>",
		"From: Lead <lead@office.example.org>",
		"To: eng@office.example.org",
		"Subject: Q2 Architecture Sync",
		"Date: Wed, 15 May 2024 09:30:00 +0800",
		"Content-Type: text/plain; charset=utf-8",
		"",
		"Agenda notes:",
		">From our last meeting we agreed on SQLite WAL.",
	}, "\r\n"))

	// 2) WorkMail Sent.
	msgWorkSent := []byte(strings.Join([]string{
		"Message-ID: <work-sent-01@corp.test>",
		"From: eng@office.example.org",
		"To: partner@example.com",
		"Subject: Re: Q2 Architecture Sync",
		"In-Reply-To: <work-2024-01@corp.test>",
		"Date: Thu, 06 Jun 2024 14:00:00 +0800",
		"Content-Type: text/plain; charset=utf-8",
		"",
		"Sounds good, proceeding with the sample.",
	}, "\r\n"))

	// 3) QQMail GBK-encoded Chinese invoice (also duplicated into QQMail 分类/财务).
	subjGBK := base64.StdEncoding.EncodeToString(mustEncodeGBK(t, "2023年11月电子发票报销单"))
	var gbkBuf bytes.Buffer
	gbkBuf.WriteString("Message-ID: <qq-gbk-01@vendor.test>\r\n")
	gbkBuf.WriteString("From: billing@vendor.test\r\n")
	gbkBuf.WriteString("To: tester@foxmail.test\r\n")
	gbkBuf.WriteString("Subject: =?GBK?B?" + subjGBK + "?=\r\n")
	gbkBuf.WriteString("Date: Sat, 18 Nov 2023 11:00:00 +0800\r\n")
	gbkBuf.WriteString("Content-Type: text/plain; charset=gbk\r\n\r\n")
	gbkBuf.Write(mustEncodeGBK(t, "这是一封 GBK 编码的财务报销合成邮件，金额 128 元。"))
	msgQQGBK := gbkBuf.Bytes()

	// 4) School normal paper email (also duplicated into School 分类/学术论文) + malformed email (must NOT drop!).
	msgSchoolPaper := []byte(strings.Join([]string{
		"Message-ID: <school-paper-01@uni.test>",
		"From: advisor@school.example.org",
		"To: student@school.example.org",
		"Subject: Distributed Systems Paper Draft",
		"Date: Mon, 12 Sep 2022 10:00:00 +0800",
		"Content-Type: text/plain; charset=utf-8",
		"",
		"Please review section 3 of the synthetic paper.",
	}, "\r\n"))

	msgMalformed := []byte(strings.Join([]string{
		"Message-ID: <school-malformed-01@uni.test>",
		"From: Broken <<>> Sender broken@example.org",
		"To: student@school.example.org",
		"Subject: Malformed Legacy Mail",
		"Date: TotallyInvalidDate",
		"Content-Type: text/plain; charset=x-bogus-charset-42",
		"",
		"Malformed message body preserved without silent drop.",
	}, "\r\n"))

	// 5) Legacy temp mail: Legacy.sbd/Google/2024.
	msgLegacyGoogle := []byte(strings.Join([]string{
		"Message-ID: <legacy-goog-01@gmail.test>",
		"From: archive-bot@example.com",
		"To: owner@gmail.example.org",
		"Subject: 历史临时清理归档检索验证",
		"Date: Fri, 08 Mar 2024 06:00:00 +0000",
		"Content-Type: text/plain; charset=utf-8",
		"",
		"Legacy temporary storage message must remain FTS5 searchable.",
	}, "\r\n"))

	// 6) Pass 2 orphan in Collect addressed to ops@example.org (recipient must not determine ownership).
	msgOrphanSample := []byte(strings.Join([]string{
		"Message-ID: <orphan-sample-01@cloud.test>",
		"Delivered-To: ops@example.org",
		"From: alerts@cloud.test",
		"To: ops@example.org",
		"Subject: Synthetic Domain Renewal Notice",
		"Date: Mon, 01 Dec 2025 12:00:00 +0000",
		"Content-Type: text/plain; charset=utf-8",
		"",
		"Only present in Collect, must backfill into example.org.",
	}, "\r\n"))

	// 7) Pass 2 orphan in Collect with unknown recipient (should backfill to Uncategorized).
	msgOrphanUnknown := []byte(strings.Join([]string{
		"Message-ID: <orphan-unknown-01@misc.test>",
		"From: sender@unknown-domain.test",
		"To: nobody@unknown-domain.test",
		"Subject: Orphan Mystery Message",
		"Date: Tue, 02 Dec 2025 12:00:00 +0000",
		"Content-Type: text/plain; charset=utf-8",
		"",
		"Must backfill to Uncategorized.",
	}, "\r\n"))

	// 8) Pass 2 orphan in QQMail 分类/财务 (no Pass 1 copy, attributed to QQMail by folder hint).
	msgOrphanQQFinance := []byte(strings.Join([]string{
		"Message-ID: <orphan-qq-fin-01@bank.test>",
		"From: stmt@bank.test",
		"To: customer@example.org",
		"Subject: 2024年年度财务对账单",
		"Date: Wed, 03 Jan 2024 09:00:00 +0800",
		"Content-Type: text/plain; charset=utf-8",
		"",
		"Only in QQMail 分类/财务.",
	}, "\r\n"))

	// 9) Draft / Template / Trash entries.
	msgDraft := []byte(strings.Join([]string{
		"Message-ID: <draft-01@example.org>",
		"From: demo@example.org",
		"To: friend@example.com",
		"Subject: Unfinished Draft",
		"Date: Thu, 04 Dec 2025 09:00:00 +0000",
		"Content-Type: text/plain; charset=utf-8",
		"",
		"Draft body text.",
	}, "\r\n"))

	// Build Thunderbird directory tree (including .sbd folders, .msf/.dat files, and 0-byte stubs).
	mustWriteFile(t, filepath.Join(srcDir, "WorkMail"), []byte{}) // 0-byte Thunderbird stub
	mustWriteFile(t, filepath.Join(srcDir, "WorkMail.msf"), []byte("msf-index-ignored"))
	mustWriteFile(t, filepath.Join(srcDir, "msgFilterRules.dat"), []byte("dat-ignored"))
	mustWriteFile(t, filepath.Join(srcDir, "WorkMail.sbd", "2024.sbd", "2024-05"),
		mboxEntry("From - Wed May 15 09:30:00 2024", msgWork))
	mustWriteFile(t, filepath.Join(srcDir, "WorkMail.sbd", "2024.sbd", "2024-05.msf"), []byte("ignored"))
	mustWriteFile(t, filepath.Join(srcDir, "WorkMail.sbd", "Sent"),
		mboxEntry("From - Thu Jun  6 14:00:00 2024", msgWorkSent))

	mustWriteFile(t, filepath.Join(srcDir, "QQMail.sbd", "2023.sbd", "2023-11"),
		mboxEntry("From - Sat Nov 18 11:00:00 2023", msgQQGBK))

	var schoolMbox bytes.Buffer
	schoolMbox.Write(mboxEntry("From - Mon Sep 12 10:00:00 2022", msgSchoolPaper))
	schoolMbox.Write(mboxEntry("From - Tue Sep 13 10:00:00 2022", msgMalformed))
	mustWriteFile(t, filepath.Join(srcDir, "School.sbd", "2022.sbd", "2022-09"), schoolMbox.Bytes())

	// Note: Legacy.sbd/Google/2024 (mixed .sbd and non-.sbd subdirs, matching real exports).
	mustWriteFile(t, filepath.Join(srcDir, "Legacy.sbd", "Google", "2024"),
		mboxEntry("From - Fri Mar  8 06:00:00 2024", msgLegacyGoogle))

	// Pass 2 folders:
	var collectMbox bytes.Buffer
	collectMbox.Write(mboxEntry("From - Wed May 15 09:30:00 2024", msgWork)) // dup of WorkMail
	collectMbox.Write(mboxEntry("From - Mon Dec  1 12:00:00 2025", msgOrphanSample))
	collectMbox.Write(mboxEntry("From - Tue Dec  2 12:00:00 2025", msgOrphanUnknown))
	mustWriteFile(t, filepath.Join(srcDir, "Collect"), collectMbox.Bytes())

	mustWriteFile(t, filepath.Join(srcDir, "School 分类.sbd", "学术论文"),
		mboxEntry("From - Mon Sep 12 10:00:00 2022", msgSchoolPaper)) // dup of School

	var qqFinMbox bytes.Buffer
	qqFinMbox.Write(mboxEntry("From - Sat Nov 18 11:00:00 2023", msgQQGBK)) // dup of QQMail
	qqFinMbox.Write(mboxEntry("From - Wed Jan  3 09:00:00 2024", msgOrphanQQFinance))
	mustWriteFile(t, filepath.Join(srcDir, "QQMail 分类.sbd", "财务"), qqFinMbox.Bytes())

	mustWriteFile(t, filepath.Join(srcDir, "Draft"),
		mboxEntry("From - Thu Dec  4 09:00:00 2025", msgDraft))

	// Expected totals:
	// Pass 1: work(1) + workSent(1) + qqGBK(1) + schoolPaper(1) + malformed(1) + legacyGoogle(1) = 6 source -> 6 newly_archived
	// Pass 2:
	//   - Collect: work(1 linked), orphanSample(1 backfill), orphanUnknown(1 backfill) = 3 source
	//   - School 分类/学术论文: schoolPaper(1 linked) = 1 source
	//   - QQMail 分类/财务: qqGBK(1 linked), orphanQQFinance(1 backfill) = 2 source
	//   - Draft: draft(1 backfill to example.org) = 1 source
	// Total: Source=13, NewlyArchived=10 (6 Pass1 + 4 Pass2 backfill), CrossFolderLinked=3, DuplicatesSkipped=0!

	// ---------- 1. Dry-Run Verification ----------
	dryJSON := filepath.Join(reportDir, "dry.json")
	dryMD := filepath.Join(reportDir, "dry.md")
	roots := map[string]string{"WorkMail": "WorkMail", "Google": "Google", "School": "School", "QQMail": "QQMail"}
	owners := map[string]string{"Draft": "example.org", "QQMail 分类": "QQMail"}
	dryRep, err := Run(ctx, Options{
		AccountRoots: roots, FolderOwners: owners, LegacyRoot: "Legacy",
		SourceDir:  srcDir,
		DataDir:    dataDir,
		DryRun:     true,
		ReportJSON: dryJSON,
		ReportMD:   dryMD,
	})
	if err != nil {
		t.Fatalf("DryRun failed: %v", err)
	}
	if !dryRep.DryRun || !dryRep.Verified {
		t.Fatalf("expected DryRun=true Verified=true, got %+v", dryRep)
	}
	if dryRep.SourceMessages != 13 || dryRep.NewlyArchived != 10 || dryRep.CrossFolderLinked != 3 || dryRep.DuplicatesSkipped != 0 || dryRep.OrphanBackfilled != 4 {
		t.Fatalf("unexpected DryRun counts: source=%d new=%d linked=%d dup=%d orphan=%d",
			dryRep.SourceMessages, dryRep.NewlyArchived, dryRep.CrossFolderLinked, dryRep.DuplicatesSkipped, dryRep.OrphanBackfilled)
	}
	if dryRep.ParseWarnings < 1 {
		t.Fatalf("expected malformed email parse warning recorded in DryRun")
	}
	// Dry-Run must NOT create dataDir!
	if _, err := os.Stat(dataDir); !os.IsNotExist(err) {
		t.Fatalf("DryRun must not create dataDir, stat err=%v", err)
	}
	// Verify JSON & MD report files exist and parse cleanly.
	jsonBytes, err := os.ReadFile(dryJSON)
	if err != nil {
		t.Fatalf("read dry JSON: %v", err)
	}
	var parsedRep ImportReport
	if err := json.Unmarshal(jsonBytes, &parsedRep); err != nil || !parsedRep.Verified {
		t.Fatalf("invalid dry JSON report: err=%v rep=%+v", err, parsedRep)
	}
	mdBytes, err := os.ReadFile(dryMD)
	if err != nil || !strings.Contains(string(mdBytes), "预检模式（DRY-RUN）") || !strings.Contains(string(mdBytes), "PASS") {
		t.Fatalf("unexpected dry MD report: err=%v", err)
	}

	// ---------- 2. First Live Import ----------
	liveJSON := filepath.Join(reportDir, "live1.json")
	liveMD := filepath.Join(reportDir, "live1.md")
	liveRep, err := Run(ctx, Options{
		AccountRoots: roots, FolderOwners: owners, LegacyRoot: "Legacy",
		SourceDir:  srcDir,
		DataDir:    dataDir,
		DryRun:     false,
		ReportJSON: liveJSON,
		ReportMD:   liveMD,
	})
	if err != nil {
		t.Fatalf("Live import 1 failed: %v", err)
	}
	if !liveRep.Verified {
		t.Fatalf("Live import 1 reconciliation failed: %+v", liveRep)
	}
	if liveRep.SourceMessages != dryRep.SourceMessages ||
		liveRep.NewlyArchived != dryRep.NewlyArchived ||
		liveRep.CrossFolderLinked != dryRep.CrossFolderLinked ||
		liveRep.DuplicatesSkipped != dryRep.DuplicatesSkipped ||
		liveRep.OrphanBackfilled != dryRep.OrphanBackfilled {
		t.Fatalf("Live counts differ from DryRun!\nDry:  %+v\nLive: %+v", dryRep, liveRep)
	}

	// Inspect SQLite & filesystem state thoroughly!
	store, err := db.Open(ctx, filepath.Join(dataDir, "db", "mailhub.sqlite"))
	if err != nil {
		t.Fatalf("open imported sqlite: %v", err)
	}
	defer store.Close()

	mgr, err := storage.NewManager(dataDir)
	if err != nil {
		t.Fatalf("open storage manager: %v", err)
	}

	// Check skeleton accounts created without plaintext credentials and with finalized defaults.
	importedWorkAcc, err := db.GetAccountByName(ctx, store.DB(), "WorkMail")
	if err != nil || importedWorkAcc.Sensitivity != db.SensitivityWork || importedWorkAcc.EncryptedCredentials != "" || importedWorkAcc.RemoteRemoveMode != db.RemoteRemoveModeExpunge {
		t.Fatalf("unexpected WorkMail skeleton: %+v err=%v", importedWorkAcc, err)
	}
	gAcc, err := db.GetAccountByName(ctx, store.DB(), "Google")
	if err != nil || gAcc.Sensitivity != db.SensitivityWork || gAcc.AuthType != "none" {
		t.Fatalf("unexpected Google skeleton: %+v err=%v", gAcc, err)
	}
	tvAcc, err := db.GetAccountByName(ctx, store.DB(), "example.org")
	if err != nil || tvAcc.AllowCustomFrom || tvAcc.AllowedFromDomainsJSON != "" && tvAcc.AllowedFromDomainsJSON != "[]" {
		t.Fatalf("unexpected example.org skeleton: %+v err=%v", tvAcc, err)
	}
	if _, err := db.GetAccountByName(ctx, store.DB(), "Uncategorized"); err != nil {
		t.Fatalf("expected Uncategorized skeleton for unattributed orphan: %v", err)
	}

	// Verify Sent landed in archive/WorkMail/Sent/2024/2024-06/...
	sentMsg, err := db.FindMessageByMessageIDHeader(ctx, store.DB(), importedWorkAcc.ID, "<work-sent-01@corp.test>")
	if err != nil || !sentMsg.IsSent || !strings.HasPrefix(sentMsg.ArchiveRelPath, "archive/WorkMail/Sent/2024/2024-06/") {
		t.Fatalf("unexpected Sent archive placement: %+v err=%v", sentMsg, err)
	}

	// Verify >From unescaping in archived WorkMail .eml AND hard link in collections/Collect/.
	workMsg, err := db.FindMessageByMessageIDHeader(ctx, store.DB(), importedWorkAcc.ID, "<work-2024-01@corp.test>")
	if err != nil {
		t.Fatalf("find workMsg: %v", err)
	}
	if err := mgr.VerifyArchive(workMsg.ArchiveRelPath, workMsg.ContentSHA256, workMsg.RawSize); err != nil {
		t.Fatalf("VerifyArchive workMsg: %v", err)
	}
	workAbs, _ := mgr.ResolveArchivePath(workMsg.ArchiveRelPath)
	workRawBytes, _ := os.ReadFile(workAbs)
	if !strings.Contains(string(workRawBytes), "\r\nFrom our last meeting") && !strings.Contains(string(workRawBytes), "\nFrom our last meeting") {
		t.Fatalf("expected >From unescaped in archived .eml, got:\n%s", string(workRawBytes))
	}

	// Verify Collect hard link shares inode with archive original.
	collectFld, err := db.GetFolderByPath(ctx, store.DB(), "Collect")
	if err != nil {
		t.Fatalf("GetFolderByPath Collect: %v", err)
	}
	collectItem, err := db.GetFolderItem(ctx, store.DB(), collectFld.ID, workMsg.ID)
	if err != nil {
		t.Fatalf("GetFolderItem Collect workMsg: %v", err)
	}
	colAbs, _ := mgr.ResolveCollectionPath(collectItem.CollectionRelPath)
	fiArch, _ := os.Stat(workAbs)
	fiCol, _ := os.Stat(colAbs)
	if !os.SameFile(fiArch, fiCol) {
		t.Fatalf("expected Collect link to be hard link to archive original")
	}

	// Verify legacy temp landed in archive/_legacy_temp/Google/2024/2024-03/..., inbox_active=false, and FTS5 searchable!
	legacyRes, err := db.SearchMessages(ctx, store.DB(), db.SearchFilter{Query: "历史临时清理归档"})
	if err != nil || len(legacyRes) != 1 {
		t.Fatalf("expected legacy temp message searchable via FTS5, got len=%d err=%v", len(legacyRes), err)
	}
	if !strings.HasPrefix(legacyRes[0].ArchiveRelPath, "archive/_legacy_temp/Google/2024/2024-03/") || legacyRes[0].InboxActive {
		t.Fatalf("unexpected legacy temp placement/flags: %+v", legacyRes[0])
	}

	// Verify GBK Chinese email decoded and indexed in FTS5!
	gbkRes, err := db.SearchMessages(ctx, store.DB(), db.SearchFilter{Query: "电子发票报销"})
	if err != nil || len(gbkRes) != 1 {
		t.Fatalf("expected GBK message searchable via FTS5, got len=%d err=%v", len(gbkRes), err)
	}

	// Verify malformed email was preserved (0 silent drop) with parse_warning set and valid .eml on disk!
	malformedMsg, err := db.FindMessageByMessageIDHeader(ctx, store.DB(), "", "<school-malformed-01@uni.test>")
	if err != nil || malformedMsg.ParseWarning == "" {
		t.Fatalf("expected malformed message preserved with parse_warning, got %+v err=%v", malformedMsg, err)
	}
	if err := mgr.VerifyArchive(malformedMsg.ArchiveRelPath, malformedMsg.ContentSHA256, malformedMsg.RawSize); err != nil {
		t.Fatalf("malformed .eml failed VerifyArchive: %v", err)
	}

	// Verify School 分类/学术论文 and QQMail 分类/财务 folder items.
	schoolItems, err := db.SearchMessages(ctx, store.DB(), db.SearchFilter{FolderPath: "School 分类/学术论文"})
	if err != nil || len(schoolItems) != 1 {
		t.Fatalf("expected 1 message in School 分类/学术论文, got %d err=%v", len(schoolItems), err)
	}
	qqFinItems, err := db.SearchMessages(ctx, store.DB(), db.SearchFilter{FolderPath: "QQMail 分类/财务"})
	if err != nil || len(qqFinItems) != 2 {
		t.Fatalf("expected 2 messages in QQMail 分类/财务, got %d err=%v", len(qqFinItems), err)
	}

	// Close store before second run.
	_ = store.Close()

	// ---------- 3. Second Live Import (Strict Idempotency) ----------
	liveRep2, err := Run(ctx, Options{
		AccountRoots: roots, FolderOwners: owners, LegacyRoot: "Legacy",
		SourceDir: srcDir,
		DataDir:   dataDir,
		DryRun:    false,
	})
	if err != nil {
		t.Fatalf("Live import 2 failed: %v", err)
	}
	if !liveRep2.Verified {
		t.Fatalf("Live import 2 reconciliation failed: %+v", liveRep2)
	}
	if liveRep2.SourceMessages != 13 || liveRep2.NewlyArchived != 0 || liveRep2.CrossFolderLinked != 0 || liveRep2.DuplicatesSkipped != 13 {
		t.Fatalf("expected strict idempotency on second run (0 new, 0 linked, 13 skipped), got: source=%d new=%d linked=%d dup=%d",
			liveRep2.SourceMessages, liveRep2.NewlyArchived, liveRep2.CrossFolderLinked, liveRep2.DuplicatesSkipped)
	}

	// Dry-run after live import must also report 0 new and 13 skipped!
	dryAfter, err := Run(ctx, Options{
		AccountRoots: roots, FolderOwners: owners, LegacyRoot: "Legacy",
		SourceDir: srcDir,
		DataDir:   dataDir,
		DryRun:    true,
	})
	if err != nil || !dryAfter.Verified || dryAfter.NewlyArchived != 0 || dryAfter.DuplicatesSkipped != 13 {
		t.Fatalf("expected post-import DryRun to report 13 skipped, got %+v err=%v", dryAfter, err)
	}
}

func TestMboxReaderNoEnvelopeLongFirstLineByteIdentical(t *testing.T) {
	// P1-4 Regression: >150 KiB first line without "From " envelope must stream verbatim with zero truncation.
	longHeaderVal := strings.Repeat("X123456789", 16*1024) // 160 KiB (> 64 KiB bufio buffer)
	rawWithTail := []byte("X-Huge-Header: " + longHeaderVal + "\r\nFrom: sender@example.com\r\nSubject: Long First Line\r\n\r\nTail body preserved.\r\n")
	if len(rawWithTail) <= 150*1024 {
		t.Fatalf("expected test input > 150 KiB, got %d", len(rawWithTail))
	}

	mr := NewMboxReader(bytes.NewReader(rawWithTail))
	r, _, err := mr.NextMessage()
	if err != nil {
		t.Fatalf("NextMessage: %v", err)
	}
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if !bytes.Equal(got, rawWithTail) {
		t.Fatalf("long non-envelope first line truncated or altered: got %d bytes, want %d bytes", len(got), len(rawWithTail))
	}
	if _, _, err := mr.NextMessage(); err != io.EOF {
		t.Fatalf("expected io.EOF after single non-envelope message, got %v", err)
	}

	// Single >160 KiB line with NO newline at all must also preserve every byte identically.
	rawNoNewline := []byte("RawNoNewlinePrefix:" + strings.Repeat("Z", 165*1024))
	mr2 := NewMboxReader(bytes.NewReader(rawNoNewline))
	r2, _, err := mr2.NextMessage()
	if err != nil {
		t.Fatalf("NextMessage 2: %v", err)
	}
	got2, err := io.ReadAll(r2)
	if err != nil {
		t.Fatalf("ReadAll 2: %v", err)
	}
	if !bytes.Equal(got2, rawNoNewline) {
		t.Fatalf("no-newline long first line mismatch: got %d bytes, want %d bytes", len(got2), len(rawNoNewline))
	}

	// End-to-end importer check: archive .eml on disk must match rawWithTail byte-for-byte.
	srcDir := t.TempDir()
	dataDir := t.TempDir()
	mustWriteFile(t, filepath.Join(srcDir, "QQMail.sbd", "2026.sbd", "2026-12"), rawWithTail)

	rep, err := Run(context.Background(), Options{AccountRoots: map[string]string{"QQMail": "QQMail", "example.org": "example.org"}, SourceDir: srcDir, DataDir: dataDir})
	if err != nil || !rep.Verified || rep.NewlyArchived != 1 {
		t.Fatalf("importer Run failed: rep=%+v err=%v", rep, err)
	}

	wantSum := sha256.Sum256(rawWithTail)
	wantHex := hex.EncodeToString(wantSum[:])
	store, err := db.OpenReadOnly(context.Background(), filepath.Join(dataDir, "db", "mailhub.sqlite"))
	if err != nil {
		t.Fatalf("OpenReadOnly: %v", err)
	}
	defer store.Close()

	msg, err := db.FindMessageBySHA256(context.Background(), store.DB(), wantHex)
	if err != nil {
		t.Fatalf("expected exact SHA-256 %s in DB (no truncation): %v", wantHex, err)
	}
	if msg.RawSize != int64(len(rawWithTail)) {
		t.Fatalf("raw_size=%d want=%d", msg.RawSize, len(rawWithTail))
	}
}

func TestDryRunExistingDBZeroBytesModifiedAndIncompatibleSchema(t *testing.T) {
	ctx := context.Background()
	srcDir := t.TempDir()
	dataDir := t.TempDir()

	sample1 := "From - Tue Dec  8 08:00:00 2026\nMessage-ID: <dr-1@example.com>\nFrom: a@example.com\nTo: b@example.org\nSubject: DryRun Baseline\nDate: Tue, 08 Dec 2026 08:00:00 +0000\n\nBaseline body.\n\n"
	mustWriteFile(t, filepath.Join(srcDir, "example.org.sbd", "2026.sbd", "2026-12"), []byte(sample1))

	// First live run creates db/mailhub.sqlite.
	repLive, err := Run(ctx, Options{AccountRoots: map[string]string{"QQMail": "QQMail", "example.org": "example.org"}, SourceDir: srcDir, DataDir: dataDir})
	if err != nil || !repLive.Verified || repLive.NewlyArchived != 1 {
		t.Fatalf("initial live run failed: rep=%+v err=%v", repLive, err)
	}

	// Add a second new message so dry-run queries existing DB AND computes new predictions.
	sample2 := "From - Tue Dec  8 09:00:00 2026\nMessage-ID: <dr-2@example.com>\nFrom: a@example.com\nTo: b@example.org\nSubject: DryRun Second\nDate: Tue, 08 Dec 2026 09:00:00 +0000\n\nSecond body.\n\n"
	mustWriteFile(t, filepath.Join(srcDir, "example.org.sbd", "2026.sbd", "2026-12"), []byte(sample1+sample2))

	dbPath := filepath.Join(dataDir, "db", "mailhub.sqlite")
	hashFileBytes := func(p string) string {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", p, err)
		}
		sum := sha256.Sum256(b)
		return hex.EncodeToString(sum[:])
	}

	beforeSHA := hashFileBytes(dbPath)
	repDry, err := Run(ctx, Options{AccountRoots: map[string]string{"QQMail": "QQMail", "example.org": "example.org"}, SourceDir: srcDir, DataDir: dataDir, DryRun: true})
	if err != nil {
		t.Fatalf("DryRun against existing DB failed: %v", err)
	}
	if !repDry.Verified || repDry.SourceMessages != 2 || repDry.DuplicatesSkipped != 1 || repDry.NewlyArchived != 1 {
		t.Fatalf("unexpected DryRun counts: %+v", repDry)
	}
	afterSHA := hashFileBytes(dbPath)
	if beforeSHA != afterSHA {
		t.Fatalf("P1-5 VIOLATION: --dry-run modified existing sqlite file: before=%s after=%s", beforeSHA, afterSHA)
	}

	// Incompatible existing DB must fail explicitly with ErrIncompatibleSchema and zero byte modification.
	badDataDir := t.TempDir()
	badDBPath := filepath.Join(badDataDir, "db", "mailhub.sqlite")
	if err := os.MkdirAll(filepath.Dir(badDBPath), 0o750); err != nil {
		t.Fatalf("mkdir bad db dir: %v", err)
	}
	rawSQL, err := sql.Open("sqlite", badDBPath)
	if err != nil {
		t.Fatalf("create incompatible sqlite: %v", err)
	}
	if _, err := rawSQL.ExecContext(ctx, `CREATE TABLE legacy_junk (id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatalf("create junk table: %v", err)
	}
	_ = rawSQL.Close()

	badBefore := hashFileBytes(badDBPath)
	_, err = Run(ctx, Options{AccountRoots: map[string]string{"QQMail": "QQMail", "example.org": "example.org"}, SourceDir: srcDir, DataDir: badDataDir, DryRun: true})
	if !errors.Is(err, db.ErrIncompatibleSchema) {
		t.Fatalf("expected db.ErrIncompatibleSchema on incompatible DB, got %v", err)
	}
	badAfter := hashFileBytes(badDBPath)
	if badBefore != badAfter {
		t.Fatalf("P1-5 VIOLATION: --dry-run modified incompatible sqlite file: before=%s after=%s", badBefore, badAfter)
	}
}

func TestExplicitOwnershipAndExistingAccount(t *testing.T) {
	ctx := context.Background()
	src, data := t.TempDir(), t.TempDir()
	raw := []byte("From - Tue Dec  8 08:00:00 2026\nFrom: sender@example.org\nTo: owner@example.org\nSubject: synthetic\n\n")
	mustWriteFile(t, filepath.Join(src, "Source.sbd", "Sent"), append(raw, 'a'))
	mustWriteFile(t, filepath.Join(src, "Source extra"), append(raw, 'b'))
	opts := Options{SourceDir: src, DataDir: data}
	if _, err := Run(ctx, opts); err == nil {
		t.Fatal("implicit import accepted")
	}
	opts.AccountRoots = map[string]string{"Source": "../escape"}
	if _, err := Run(ctx, opts); err == nil {
		t.Fatal("unsafe mapping accepted")
	}
	opts.AccountRoots["Source"] = "Existing"
	path := filepath.Join(data, "db", "mailhub.sqlite")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	store, err := db.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	acc := &db.Account{Name: "Existing", ProviderType: "legacy", Sensitivity: db.SensitivityWork, AuthType: "oauth2", RemoteRemoveMode: db.RemoteRemoveModeRemoveInboxLabel, AllowCustomFrom: true, AllowedFromDomainsJSON: `["example.org"]`}
	if err := db.CreateAccount(ctx, store.DB(), acc); err != nil {
		t.Fatal(err)
	}
	report, err := Run(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	if report.NewlyArchived != 2 || report.OrphanBackfilled != 1 {
		t.Fatal("unexpected mapping totals")
	}
	got, err := db.GetAccountByName(ctx, store.DB(), acc.Name)
	if err != nil || got.ID != acc.ID || got.ProviderType != acc.ProviderType || got.Sensitivity != acc.Sensitivity || got.RemoteRemoveMode != acc.RemoteRemoveMode || got.AuthType != acc.AuthType || !got.AllowCustomFrom || got.AllowedFromDomainsJSON != acc.AllowedFromDomainsJSON {
		t.Fatal("existing settings changed")
	}
	unknown, err := db.GetAccountByName(ctx, store.DB(), uncategorizedAccount)
	if err != nil || unknown.Sensitivity != db.SensitivityWork || unknown.AllowCustomFrom || unknown.AuthType != "none" {
		t.Fatal("unmapped folder incorrectly bound")
	}
}
