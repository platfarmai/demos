package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/platfarmai/sdk/go/pfclient"
	"github.com/platfarmai/sdk/go/pform"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	taskLeaseDuration = 2 * time.Minute
	maxTransferBytes  = 64 << 20 // 64 MiB cap per file/URL transfer
)

// Worker executes async import, export, archive_zip, and fetch_url tasks using two-phase DB leases.
type Worker struct {
	db       *gorm.DB
	pfc      *pfclient.Client
	wakeCh   chan struct{}
	stopOnce sync.Once
	stopCh   chan struct{}
	wg       sync.WaitGroup
}

func newWorker(db *gorm.DB, pfc *pfclient.Client) *Worker {
	if pfc == nil {
		pfc = pfclient.FromEnv()
	}
	return &Worker{
		db:     db,
		pfc:    pfc,
		wakeCh: make(chan struct{}, 1),
		stopCh: make(chan struct{}),
	}
}

// Start launches the background polling & wakeup loop.
func (w *Worker) Start() {
	w.wg.Add(1)
	go w.loop()
}

// Stop signals the worker to exit and waits for any in-flight task step to finish.
func (w *Worker) Stop() {
	w.stopOnce.Do(func() {
		close(w.stopCh)
	})
	w.wg.Wait()
}

// Wake nudges the worker immediately after a new task is enqueued.
func (w *Worker) Wake() {
	if w == nil {
		return
	}
	select {
	case w.wakeCh <- struct{}{}:
	default:
	}
}

func (w *Worker) loop() {
	defer w.wg.Done()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	go func() {
		<-w.stopCh
		cancel()
	}()

	ticker := time.NewTicker(400 * time.Millisecond)
	defer ticker.Stop()

	w.drainAvailable(ctx)

	for {
		select {
		case <-w.stopCh:
			return
		case <-w.wakeCh:
			w.drainAvailable(ctx)
		case <-ticker.C:
			w.drainAvailable(ctx)
		}
	}
}

func (w *Worker) drainAvailable(ctx context.Context) {
	for i := 0; i < 32; i++ {
		select {
		case <-w.stopCh:
			return
		default:
		}
		processed, err := w.processOne(ctx)
		if err != nil {
			if !errors.Is(err, context.Canceled) {
				log.Printf("svc-io worker error: %v", err)
			}
			return
		}
		if !processed {
			return
		}
	}
}

// claimNextTask atomically transitions one pending (or lease-expired running) task to running
// and commits immediately so no DB transaction or connection is held during file/HTTP I/O.
func (w *Worker) claimNextTask(ctx context.Context) (*IOTask, error) {
	now := time.Now().UTC()
	leaseUntil := now.Add(taskLeaseDuration)

	var claimed *IOTask
	err := pform.Transaction(ctx, w.db, func(tx *gorm.DB) error {
		q := tx.Model(&IOTask{}).
			Where("status = ? OR (status = ? AND lease_until IS NOT NULL AND lease_until < ?)", "pending", "running", now).
			Order("id ASC").
			Limit(1)
		if tx.Dialector != nil && tx.Dialector.Name() == "postgres" {
			q = q.Clauses(clause.Locking{Strength: "UPDATE", Options: "SKIP LOCKED"})
		}

		var cand IOTask
		if err := q.First(&cand).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return nil
			}
			return err
		}

		res := tx.Model(&IOTask{}).
			Where("id = ? AND (status = ? OR (status = ? AND lease_until < ?))", cand.ID, "pending", "running", now).
			Updates(map[string]any{
				"status":      "running",
				"lease_until": leaseUntil,
			})
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return nil
		}
		cand.Status = "running"
		cand.LeaseUntil = &leaseUntil
		claimed = &cand
		return nil
	})
	return claimed, err
}

func (w *Worker) processOne(ctx context.Context) (bool, error) {
	task, err := w.claimNextTask(ctx)
	if err != nil || task == nil {
		return false, err
	}

	oboCtx := pfclient.WithRequestID(ctx, fmt.Sprintf("io-task-%d", task.ID))

	switch task.Direction {
	case "export":
		w.executeExport(oboCtx, task)
	case "import":
		w.executeImport(oboCtx, task)
	case "archive_zip":
		w.executeArchiveZip(oboCtx, task)
	case "fetch_url":
		w.executeFetchURL(oboCtx, task)
	default:
		w.failTask(ctx, task, fmt.Sprintf("unsupported task direction: %s", task.Direction))
	}
	return true, nil
}

func (w *Worker) isTaskCanceled(ctx context.Context, taskID int64) bool {
	var status string
	if err := w.db.WithContext(ctx).Model(&IOTask{}).Where("id = ?", taskID).Pluck("status", &status).Error; err == nil {
		return status == "canceled"
	}
	return false
}

func (w *Worker) failTask(ctx context.Context, task *IOTask, errMsg string) {
	if w.isTaskCanceled(ctx, task.ID) {
		return
	}
	fin := time.Now().UTC()
	_ = w.db.WithContext(ctx).Model(&IOTask{}).
		Where("id = ? AND status != ?", task.ID, "canceled").
		Updates(map[string]any{
			"status":      "failed",
			"last_error":  truncateStr(errMsg, 1000),
			"lease_until": nil,
			"finished_at": &fin,
		}).Error

	rtCtx, rtCancel := context.WithTimeout(ctx, 2*time.Second)
	defer rtCancel()
	_ = w.pfc.RealtimePush(rtCtx, pfclient.RealtimePushRequest{
		TenantID: task.TenantID,
		UserID:   task.UserID,
		Event:    "io.task.completed",
		Data: map[string]any{
			"taskId":    task.ID,
			"direction": task.Direction,
			"status":    "failed",
			"error":     errMsg,
		},
	})
}

func (w *Worker) loadProfile(ctx context.Context, tenantID int, code string) (*IOProfile, []ColumnSpec) {
	code = strings.TrimSpace(code)
	if code == "" {
		return nil, nil
	}
	var prof IOProfile
	err := w.db.WithContext(ctx).
		Where("code = ? AND (tenant_id = 0 OR tenant_id = ?)", code, tenantID).
		Order("tenant_id DESC").
		First(&prof).Error
	if err != nil {
		return nil, nil
	}
	hydrateProfile(&prof)
	return &prof, prof.Columns
}

// ── 1. Export Execution ─────────────────────────────────────────────

type exportInlineEnvelope struct {
	Rows        []map[string]any  `json:"rows"`
	Columns     []ColumnSpec      `json:"columns"`
	MaskColumns map[string]string `json:"maskColumns"`
}

func parseExportInline(raw string) ([]map[string]any, []ColumnSpec, map[string]string, bool, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil, nil, false, nil
	}
	if strings.HasPrefix(trimmed, "[") {
		var rows []map[string]any
		dec := json.NewDecoder(strings.NewReader(trimmed))
		dec.UseNumber()
		if err := dec.Decode(&rows); err != nil {
			return nil, nil, nil, false, err
		}
		return rows, nil, nil, true, nil
	}
	var env exportInlineEnvelope
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&env); err != nil {
		return nil, nil, nil, false, err
	}
	return env.Rows, env.Columns, env.MaskColumns, env.Rows != nil, nil
}

func (w *Worker) executeExport(ctx context.Context, task *IOTask) {
	prof, cols := w.loadProfile(ctx, task.TenantID, task.ProfileCode)

	inlineRows, inlineCols, maskOverrides, hasInlineRows, inlineErr := parseExportInline(task.InlinePayloadJSON)
	if inlineErr != nil {
		w.failTask(ctx, task, "invalid inline export payload: "+inlineErr.Error())
		return
	}
	if len(inlineCols) > 0 {
		cols = inlineCols
	}
	if len(maskOverrides) > 0 && len(cols) > 0 {
		merged := make([]ColumnSpec, len(cols))
		copy(merged, cols)
		for i := range merged {
			if m, ok := maskOverrides[merged[i].Key]; ok {
				merged[i].Mask = m
			}
		}
		cols = merged
	}

	var rows []map[string]any
	sourcePath := strings.TrimSpace(task.SourcePath)
	if sourcePath == "" && prof != nil && strings.TrimSpace(prof.ExportSourcePath) != "" {
		sourcePath = strings.TrimSpace(prof.ExportSourcePath)
	}

	switch {
	case hasInlineRows:
		rows = inlineRows

	case sourcePath != "":
		fetched, fErr := w.fetchRowsFromEndpoint(ctx, sourcePath)
		if fErr != nil {
			w.failTask(ctx, task, "fetch source_path failed: "+fErr.Error())
			return
		}
		rows = fetched

	default:
		stagedRows, sErr := w.loadStagedRows(ctx, task.TenantID, task.ProfileCode)
		if sErr != nil {
			w.failTask(ctx, task, "load staged records failed: "+sErr.Error())
			return
		}
		rows = stagedRows
	}

	if w.isTaskCanceled(ctx, task.ID) {
		return
	}

	if len(cols) == 0 && len(maskOverrides) > 0 {
		cols = InferColumns(rows)
		for i := range cols {
			if m, ok := maskOverrides[cols[i].Key]; ok {
				cols[i].Mask = m
			}
		}
	}

	sheetName := "Export"
	if prof != nil && prof.Name != "" {
		sheetName = prof.Name
	} else if task.ProfileCode != "" {
		sheetName = task.ProfileCode
	}

	format := strings.ToLower(strings.TrimSpace(task.Format))
	if format == "" {
		format = "xlsx"
	}

	var (
		rendered []byte
		encErr   error
	)
	switch format {
	case "xlsx":
		rendered, encErr = EncodeXLSX(sheetName, cols, rows)
	case "csv":
		rendered, encErr = EncodeCSV(cols, rows)
	case "jsonl":
		rendered, encErr = EncodeJSONL(cols, rows)
	default:
		encErr = fmt.Errorf("unsupported export format: %s", format)
	}
	if encErr != nil {
		w.failTask(ctx, task, "encode export failed: "+encErr.Error())
		return
	}

	ext := extForFormat(format)
	filename := sanitizeFilename(task.ResultFilename)
	if filename == "" {
		tag := task.ProfileCode
		if tag == "" {
			tag = "data"
		}
		filename = fmt.Sprintf("export_%s_%d%s", tag, task.ID, ext)
	} else if !strings.HasSuffix(strings.ToLower(filename), ext) {
		filename += ext
	}

	mime := mimeForFormat(format)
	var (
		resultFileID int64
		fallbackB64  string
	)
	if ticket, upErr := w.pfc.FileUploadBytes(ctx, filename, mime, rendered, "private"); upErr == nil && ticket != nil && ticket.FileID > 0 {
		resultFileID = ticket.FileID
	} else {
		fallbackB64 = base64.StdEncoding.EncodeToString(rendered)
	}

	if w.isTaskCanceled(ctx, task.ID) {
		return
	}

	fin := time.Now().UTC()
	_ = w.db.WithContext(ctx).Model(&IOTask{}).
		Where("id = ? AND status != ?", task.ID, "canceled").
		Updates(map[string]any{
			"status":            "succeeded",
			"result_file_id":    resultFileID,
			"result_filename":   filename,
			"fallback_blob_b64": fallbackB64,
			"total_rows":        len(rows),
			"processed_rows":    len(rows),
			"success_rows":      len(rows),
			"failed_rows":       0,
			"last_error":        "",
			"lease_until":       nil,
			"finished_at":       &fin,
		}).Error

	w.notifyCompletion(ctx, task, "succeeded", len(rows), len(rows), 0, resultFileID, 0, filename)
}

func (w *Worker) fetchRowsFromEndpoint(ctx context.Context, sourcePath string) ([]map[string]any, error) {
	cleanPath, vErr := validateInternalGatewayAPIPath(sourcePath)
	if vErr != nil {
		return nil, vErr
	}
	var raw json.RawMessage
	if err := w.pfc.DoJSON(ctx, http.MethodGet, cleanPath, nil, &raw); err != nil {
		return nil, err
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, nil
	}

	decodeSlice := func(b []byte) ([]map[string]any, error) {
		dec := json.NewDecoder(bytes.NewReader(b))
		dec.UseNumber()
		var arr []map[string]any
		if err := dec.Decode(&arr); err != nil {
			return nil, err
		}
		return arr, nil
	}

	if trimmed[0] == '[' {
		return decodeSlice(trimmed)
	}

	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &envelope); err != nil {
		return nil, fmt.Errorf("unexpected export source response shape")
	}
	for _, key := range []string{"data", "items", "plans", "records", "rows", "tasks", "profiles"} {
		if sub, ok := envelope[key]; ok {
			subTrim := bytes.TrimSpace(sub)
			if len(subTrim) > 0 && subTrim[0] == '[' {
				return decodeSlice(subTrim)
			}
		}
	}
	// Fallback: look for first top-level array field
	for _, sub := range envelope {
		subTrim := bytes.TrimSpace(sub)
		if len(subTrim) > 0 && subTrim[0] == '[' {
			if arr, err := decodeSlice(subTrim); err == nil {
				return arr, nil
			}
		}
	}
	return nil, nil
}

func (w *Worker) loadStagedRows(ctx context.Context, tenantID int, profileCode string) ([]map[string]any, error) {
	tctx := pform.WithTenantID(ctx, tenantID)
	trepo := pform.NewTenantRepo[IOStagedRecord](w.db)
	scopes := []func(*gorm.DB) *gorm.DB{
		func(db *gorm.DB) *gorm.DB {
			if strings.TrimSpace(profileCode) != "" {
				db = db.Where("profile_code = ?", strings.TrimSpace(profileCode))
			}
			return db.Order("id ASC")
		},
	}
	items, err := trepo.All(tctx, scopes...)
	if err != nil {
		return nil, err
	}
	rows := make([]map[string]any, 0, len(items))
	for _, it := range items {
		dec := json.NewDecoder(strings.NewReader(it.DataJSON))
		dec.UseNumber()
		var m map[string]any
		if err := dec.Decode(&m); err == nil && m != nil {
			rows = append(rows, m)
		}
	}
	return rows, nil
}

// ── 2. Import Execution ─────────────────────────────────────────────

type importErrorEntry struct {
	RowNumber   int
	RawData     string
	ErrorReason string
}

func (w *Worker) executeImport(ctx context.Context, task *IOTask) {
	prof, cols := w.loadProfile(ctx, task.TenantID, task.ProfileCode)
	batchSize := 100
	if prof != nil && prof.BatchSize > 0 {
		batchSize = prof.BatchSize
	}
	targetWebhook := strings.TrimSpace(task.TargetWebhook)
	if targetWebhook == "" && prof != nil && strings.TrimSpace(prof.ImportWebhook) != "" {
		targetWebhook = strings.TrimSpace(prof.ImportWebhook)
	}
	if targetWebhook != "" {
		validHook, whErr := validateInternalGatewayAPIPath(targetWebhook)
		if whErr != nil {
			w.failTask(ctx, task, "invalid target_webhook: "+whErr.Error())
			return
		}
		targetWebhook = validHook
	}

	var (
		parsedRows []ParsedRow
		parseErr   error
	)

	switch {
	case task.SourceFileID > 0:
		rawBytes, _, dlErr := w.pfc.FileDownloadBytes(ctx, task.SourceFileID, maxTransferBytes)
		if dlErr != nil {
			if task.FallbackBlobB64 != "" {
				rawBytes, dlErr = base64.StdEncoding.DecodeString(task.FallbackBlobB64)
			}
			if dlErr != nil {
				w.failTask(ctx, task, "download source file from svc-file failed: "+dlErr.Error())
				return
			}
		}
		parsedRows, parseErr = decodeImportPayload(rawBytes, task.Format, cols)

	case task.FallbackBlobB64 != "":
		rawBytes, bErr := base64.StdEncoding.DecodeString(task.FallbackBlobB64)
		if bErr != nil {
			w.failTask(ctx, task, "decode inline base64 file failed: "+bErr.Error())
			return
		}
		parsedRows, parseErr = decodeImportPayload(rawBytes, task.Format, cols)

	case strings.TrimSpace(task.InlinePayloadJSON) != "":
		var rawMaps []map[string]any
		dec := json.NewDecoder(strings.NewReader(task.InlinePayloadJSON))
		dec.UseNumber()
		if jErr := dec.Decode(&rawMaps); jErr != nil {
			w.failTask(ctx, task, "decode inline rows json failed: "+jErr.Error())
			return
		}
		parsedRows = make([]ParsedRow, 0, len(rawMaps))
		for i, m := range rawMaps {
			parsedRows = append(parsedRows, ParsedRow{RowNum: i + 1, Data: m})
		}

	default:
		w.failTask(ctx, task, "missing import source (sourceFileId or inline payload required)")
		return
	}

	if parseErr != nil {
		w.failTask(ctx, task, "parse import file failed: "+parseErr.Error())
		return
	}

	if w.isTaskCanceled(ctx, task.ID) {
		return
	}

	totalRows := len(parsedRows)
	type validCandidate struct {
		rowNum int
		clean  map[string]any
		rawStr string
	}

	var (
		validList []validCandidate
		errRows   []importErrorEntry
	)

	for _, pr := range parsedRows {
		rawJSONBytes, _ := json.Marshal(pr.Data)
		rawStr := string(rawJSONBytes)

		clean, reason := ValidateAndCoerceRow(pr.Data, cols)
		if reason != "" {
			errRows = append(errRows, importErrorEntry{
				RowNumber:   pr.RowNum,
				RawData:     rawStr,
				ErrorReason: reason,
			})
			continue
		}
		validList = append(validList, validCandidate{
			rowNum: pr.RowNum,
			clean:  clean,
			rawStr: rawStr,
		})
	}

	processedRows := len(errRows)
	successRows := 0

	// FlushInitial progress
	_ = w.db.WithContext(ctx).Model(&IOTask{}).
		Where("id = ? AND status = ?", task.ID, "running").
		Updates(map[string]any{
			"total_rows":     totalRows,
			"processed_rows": processedRows,
			"failed_rows":    len(errRows),
		}).Error

	for start := 0; start < len(validList); start += batchSize {
		if w.isTaskCanceled(ctx, task.ID) {
			return
		}
		end := start + batchSize
		if end > len(validList) {
			end = len(validList)
		}
		batch := validList[start:end]

		if targetWebhook != "" {
			payloadRows := make([]map[string]any, len(batch))
			for i, item := range batch {
				payloadRows[i] = item.clean
			}
			var hookResp struct {
				Rejected []struct {
					Index  int    `json:"index"`
					Reason string `json:"reason"`
				} `json:"rejected"`
			}
			hErr := w.pfc.DoJSON(ctx, http.MethodPost, targetWebhook, map[string]any{
				"taskId":      task.ID,
				"tenantId":    task.TenantID,
				"profileCode": task.ProfileCode,
				"rows":        payloadRows,
			}, &hookResp)

			if hErr != nil {
				for _, item := range batch {
					errRows = append(errRows, importErrorEntry{
						RowNumber:   item.rowNum,
						RawData:     item.rawStr,
						ErrorReason: "目标 Webhook 写入失败: " + hErr.Error(),
					})
				}
			} else if len(hookResp.Rejected) > 0 {
				rejMap := make(map[int]string, len(hookResp.Rejected))
				for _, r := range hookResp.Rejected {
					rejMap[r.Index] = r.Reason
				}
				for idx, item := range batch {
					if reason, rejected := rejMap[idx]; rejected {
						if reason == "" {
							reason = "业务服务拒绝该行"
						}
						errRows = append(errRows, importErrorEntry{
							RowNumber:   item.rowNum,
							RawData:     item.rawStr,
							ErrorReason: reason,
						})
					} else {
						successRows++
					}
				}
			} else {
				successRows += len(batch)
			}
		} else {
			records := make([]IOStagedRecord, len(batch))
			now := time.Now().UTC()
			for i, item := range batch {
				b, _ := json.Marshal(item.clean)
				records[i] = IOStagedRecord{
					TenantID:    task.TenantID,
					TaskID:      task.ID,
					ProfileCode: task.ProfileCode,
					RowNum:      item.rowNum,
					DataJSON:    string(b),
					CreatedAt:   now,
				}
			}
			if insErr := w.db.WithContext(ctx).Create(&records).Error; insErr != nil {
				for _, item := range batch {
					errRows = append(errRows, importErrorEntry{
						RowNumber:   item.rowNum,
						RawData:     item.rawStr,
						ErrorReason: "本地暂存写入失败: " + insErr.Error(),
					})
				}
			} else {
				successRows += len(batch)
			}
		}

		processedRows += len(batch)
		leaseUntil := time.Now().UTC().Add(taskLeaseDuration)
		_ = w.db.WithContext(ctx).Model(&IOTask{}).
			Where("id = ? AND status = ?", task.ID, "running").
			Updates(map[string]any{
				"processed_rows": processedRows,
				"success_rows":   successRows,
				"failed_rows":    len(errRows),
				"lease_until":    leaseUntil,
			}).Error
	}

	failedRows := len(errRows)
	var (
		errorFileID    int64
		fallbackErrB64 string
		lastError      string
	)
	if failedRows > 0 {
		errorFileID, fallbackErrB64 = w.uploadErrorReportCSV(ctx, task.ID, errRows)
		if successRows > 0 {
			lastError = fmt.Sprintf("共 %d 行校验或入库失败，请下载错误报告核对修正", failedRows)
		} else {
			lastError = fmt.Sprintf("全部 %d 行导入失败：%s", failedRows, errRows[0].ErrorReason)
		}
	}

	finalStatus := "succeeded"
	if failedRows > 0 {
		if successRows > 0 {
			finalStatus = "partial_failed"
		} else {
			finalStatus = "failed"
		}
	}

	if w.isTaskCanceled(ctx, task.ID) {
		return
	}

	fin := time.Now().UTC()
	_ = w.db.WithContext(ctx).Model(&IOTask{}).
		Where("id = ? AND status != ?", task.ID, "canceled").
		Updates(map[string]any{
			"status":           finalStatus,
			"total_rows":       totalRows,
			"processed_rows":   totalRows,
			"success_rows":     successRows,
			"failed_rows":      failedRows,
			"error_file_id":    errorFileID,
			"fallback_err_b64": fallbackErrB64,
			"last_error":       truncateStr(lastError, 1000),
			"lease_until":      nil,
			"finished_at":      &fin,
		}).Error

	w.notifyCompletion(ctx, task, finalStatus, totalRows, successRows, failedRows, task.ResultFileID, errorFileID, "")
}

func decodeImportPayload(raw []byte, hint string, cols []ColumnSpec) ([]ParsedRow, error) {
	detected := DetectFormat(raw, hint)
	switch detected {
	case "xlsx":
		grid, err := DecodeXLSX(raw)
		if err != nil {
			return nil, err
		}
		return MapSheetGrid(grid, cols), nil
	case "jsonl":
		return DecodeJSONL(raw, cols)
	default:
		return DecodeCSV(raw, cols)
	}
}

func (w *Worker) uploadErrorReportCSV(ctx context.Context, taskID int64, errRows []importErrorEntry) (int64, string) {
	errCols := []ColumnSpec{
		{Key: "rowNumber", Header: "行号", Type: "int"},
		{Key: "rawData", Header: "原始数据", Type: "string"},
		{Key: "errorReason", Header: "错误原因", Type: "string"},
	}
	errMaps := make([]map[string]any, len(errRows))
	for i, er := range errRows {
		errMaps[i] = map[string]any{
			"rowNumber":   er.RowNumber,
			"rawData":     er.RawData,
			"errorReason": er.ErrorReason,
		}
	}
	csvBytes, err := EncodeCSV(errCols, errMaps)
	if err != nil {
		return 0, ""
	}
	errFilename := fmt.Sprintf("error_report_task_%d.csv", taskID)
	if ticket, upErr := w.pfc.FileUploadBytes(ctx, errFilename, "text/csv; charset=utf-8", csvBytes, "private"); upErr == nil && ticket != nil && ticket.FileID > 0 {
		return ticket.FileID, ""
	}
	return 0, base64.StdEncoding.EncodeToString(csvBytes)
}

// ── 3. Async Batch .zip Packaging of svc-file Objects (archive_zip) ─

type archiveTaskPayload struct {
	FileIDs []int64 `json:"fileIds"`
}

func (w *Worker) executeArchiveZip(ctx context.Context, task *IOTask) {
	var payload archiveTaskPayload
	if err := json.Unmarshal([]byte(task.InlinePayloadJSON), &payload); err != nil || len(payload.FileIDs) == 0 {
		w.failTask(ctx, task, "invalid archive_zip fileIds payload")
		return
	}

	var zipBuf bytes.Buffer
	zw := zip.NewWriter(&zipBuf)
	usedNames := make(map[string]int, len(payload.FileIDs))

	var (
		successCount int
		errRows      []importErrorEntry
	)

	for idx, fid := range payload.FileIDs {
		if w.isTaskCanceled(ctx, task.ID) {
			return
		}
		rawBytes, meta, dlErr := w.pfc.FileDownloadBytes(ctx, fid, maxTransferBytes)
		if dlErr != nil {
			errRows = append(errRows, importErrorEntry{
				RowNumber:   idx + 1,
				RawData:     fmt.Sprintf(`{"fileId":%d}`, fid),
				ErrorReason: dlErr.Error(),
			})
			continue
		}

		baseName := fmt.Sprintf("file_%d.bin", fid)
		if meta != nil && strings.TrimSpace(meta.Filename) != "" {
			baseName = sanitizeFilename(meta.Filename)
		}
		entryName := uniqueArchiveEntryName(baseName, usedNames)

		hdr := &zip.FileHeader{
			Name:     entryName,
			Method:   zip.Deflate,
			Modified: time.Now().UTC(),
		}
		fw, cErr := zw.CreateHeader(hdr)
		if cErr != nil {
			errRows = append(errRows, importErrorEntry{
				RowNumber:   idx + 1,
				RawData:     fmt.Sprintf(`{"fileId":%d}`, fid),
				ErrorReason: cErr.Error(),
			})
			continue
		}
		if _, wErr := fw.Write(rawBytes); wErr != nil {
			errRows = append(errRows, importErrorEntry{
				RowNumber:   idx + 1,
				RawData:     fmt.Sprintf(`{"fileId":%d}`, fid),
				ErrorReason: wErr.Error(),
			})
			continue
		}
		successCount++
	}

	if err := zw.Close(); err != nil {
		w.failTask(ctx, task, "finalize zip archive failed: "+err.Error())
		return
	}

	totalCount := len(payload.FileIDs)
	failedCount := len(errRows)
	if successCount == 0 {
		reason := "no files could be archived"
		if failedCount > 0 {
			reason = errRows[0].ErrorReason
		}
		w.failTask(ctx, task, reason)
		return
	}

	archiveName := sanitizeFilename(task.ResultFilename)
	if archiveName == "" {
		archiveName = fmt.Sprintf("archive_%d.zip", task.ID)
	}
	if !strings.HasSuffix(strings.ToLower(archiveName), ".zip") {
		archiveName += ".zip"
	}

	zipBytes := zipBuf.Bytes()
	var (
		resultFileID int64
		fallbackB64  string
	)
	if ticket, upErr := w.pfc.FileUploadBytes(ctx, archiveName, "application/zip", zipBytes, "private"); upErr == nil && ticket != nil && ticket.FileID > 0 {
		resultFileID = ticket.FileID
	} else {
		fallbackB64 = base64.StdEncoding.EncodeToString(zipBytes)
	}

	var (
		errorFileID    int64
		fallbackErrB64 string
		lastError      string
		finalStatus    = "succeeded"
	)
	if failedCount > 0 {
		errorFileID, fallbackErrB64 = w.uploadErrorReportCSV(ctx, task.ID, errRows)
		finalStatus = "partial_failed"
		lastError = fmt.Sprintf("%d/%d 个源文件拉取失败，其余已成功打包", failedCount, totalCount)
	}

	fin := time.Now().UTC()
	_ = w.db.WithContext(ctx).Model(&IOTask{}).
		Where("id = ? AND status != ?", task.ID, "canceled").
		Updates(map[string]any{
			"status":            finalStatus,
			"result_file_id":    resultFileID,
			"result_filename":   archiveName,
			"error_file_id":     errorFileID,
			"fallback_blob_b64": fallbackB64,
			"fallback_err_b64":  fallbackErrB64,
			"total_rows":        totalCount,
			"processed_rows":    totalCount,
			"success_rows":      successCount,
			"failed_rows":       failedCount,
			"last_error":        truncateStr(lastError, 1000),
			"lease_until":       nil,
			"finished_at":       &fin,
		}).Error

	w.notifyCompletion(ctx, task, finalStatus, totalCount, successCount, failedCount, resultFileID, errorFileID, archiveName)
}

func uniqueArchiveEntryName(name string, used map[string]int) string {
	key := strings.ToLower(name)
	count := used[key]
	used[key] = count + 1
	if count == 0 {
		return name
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	return fmt.Sprintf("%s_%d%s", stem, count+1, ext)
}

// ── 4. Async Remote URL-to-svc-file Offline Transfer (fetch_url) ────

func allowPrivateFetch() bool {
	v := strings.TrimSpace(os.Getenv("IO_ALLOW_PRIVATE_FETCH"))
	return v == "1" || strings.EqualFold(v, "true")
}

func isBlockedFetchIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	if ip4 := ip.To4(); ip4 != nil {
		// Block 0.0.0.0/8, 100.64.0.0/10 (CGNAT), 169.254.0.0/16 (cloud metadata)
		if ip4[0] == 0 || ip4[0] == 127 || (ip4[0] == 100 && ip4[1] >= 64 && ip4[1] <= 127) || (ip4[0] == 169 && ip4[1] == 254) {
			return true
		}
	}
	return false
}

// ValidateRemoteFetchURL enforces SSRF protections unless IO_ALLOW_PRIVATE_FETCH=1 is explicitly set.
func ValidateRemoteFetchURL(ctx context.Context, rawURL string) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, errors.New("sourceUrl 必须为合法的 http/https URL")
	}
	if allowPrivateFetch() {
		return u, nil
	}

	host := strings.ToLower(strings.TrimSpace(u.Hostname()))
	if host == "localhost" || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") || !strings.Contains(host, ".") {
		return nil, fmt.Errorf("SSRF 防护拦截：禁止访问内网或本地主机 %q", host)
	}
	if ip := net.ParseIP(host); ip != nil {
		if isBlockedFetchIP(ip) {
			return nil, fmt.Errorf("SSRF 防护拦截：禁止访问私有/回环地址 %q", host)
		}
		return u, nil
	}

	resolveCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	addrs, lErr := net.DefaultResolver.LookupIPAddr(resolveCtx, host)
	if lErr != nil || len(addrs) == 0 {
		return nil, fmt.Errorf("无法解析远程域名 %q: %v", host, lErr)
	}
	for _, a := range addrs {
		if isBlockedFetchIP(a.IP) {
			return nil, fmt.Errorf("SSRF 防护拦截：域名 %q 解析至内网/回环 IP %s", host, a.IP.String())
		}
	}
	return u, nil
}

func newSafeFetchHTTPClient() *http.Client {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	tr := &http.Transport{
		Proxy: func(req *http.Request) (*url.URL, error) {
			if p := strings.TrimSpace(os.Getenv("PF_OUTBOUND_PROXY")); p != "" && !allowPrivateFetch() {
				return url.Parse(p)
			}
			return http.ProxyFromEnvironment(req)
		},
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			if allowPrivateFetch() {
				return dialer.DialContext(ctx, network, addr)
			}
			host, port, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil || len(ips) == 0 {
				return nil, fmt.Errorf("resolve host %q failed: %v", host, err)
			}
			for _, ipAddr := range ips {
				if isBlockedFetchIP(ipAddr.IP) {
					return nil, fmt.Errorf("ssrf guard blocked private/loopback IP %s", ipAddr.IP.String())
				}
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
		},
	}
	return &http.Client{
		Timeout:   30 * time.Second,
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			_, err := ValidateRemoteFetchURL(req.Context(), req.URL.String())
			return err
		},
	}
}

func (w *Worker) executeFetchURL(ctx context.Context, task *IOTask) {
	u, vErr := ValidateRemoteFetchURL(ctx, task.SourcePath)
	if vErr != nil {
		w.failTask(ctx, task, vErr.Error())
		return
	}

	hc := newSafeFetchHTTPClient()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		w.failTask(ctx, task, err.Error())
		return
	}
	req.Header.Set("User-Agent", "PlatFarm-svc-io/0.1")

	resp, err := hc.Do(req)
	if err != nil {
		w.failTask(ctx, task, "fetch remote url failed: "+err.Error())
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		w.failTask(ctx, task, fmt.Sprintf("remote server returned HTTP %d", resp.StatusCode))
		return
	}

	body, rErr := io.ReadAll(io.LimitReader(resp.Body, maxTransferBytes+1))
	if rErr != nil {
		w.failTask(ctx, task, "read remote stream failed: "+rErr.Error())
		return
	}
	if int64(len(body)) > maxTransferBytes {
		w.failTask(ctx, task, "remote payload exceeds 64 MiB limit")
		return
	}

	filename := sanitizeFilename(task.ResultFilename)
	if filename == "" {
		base := sanitizeFilename(path.Base(u.Path))
		if base == "" || base == "." || base == "/" {
			base = fmt.Sprintf("fetched_%d.bin", task.ID)
		}
		filename = base
	}

	mime := strings.TrimSpace(resp.Header.Get("Content-Type"))
	if mime == "" {
		mime = "application/octet-stream"
	}

	var (
		resultFileID int64
		fallbackB64  string
	)
	if ticket, upErr := w.pfc.FileUploadBytes(ctx, filename, mime, body, "private"); upErr == nil && ticket != nil && ticket.FileID > 0 {
		resultFileID = ticket.FileID
	} else {
		fallbackB64 = base64.StdEncoding.EncodeToString(body)
	}

	fin := time.Now().UTC()
	_ = w.db.WithContext(ctx).Model(&IOTask{}).
		Where("id = ? AND status != ?", task.ID, "canceled").
		Updates(map[string]any{
			"status":            "succeeded",
			"result_file_id":    resultFileID,
			"result_filename":   filename,
			"fallback_blob_b64": fallbackB64,
			"total_rows":        1,
			"processed_rows":    1,
			"success_rows":      1,
			"failed_rows":       0,
			"last_error":        "",
			"lease_until":       nil,
			"finished_at":       &fin,
		}).Error

	w.notifyCompletion(ctx, task, "succeeded", 1, 1, 0, resultFileID, 0, filename)
}

// ── Shared Telemetry & Helpers ──────────────────────────────────────

func (w *Worker) notifyCompletion(
	ctx context.Context,
	task *IOTask,
	status string,
	totalRows, successRows, failedRows int,
	resultFileID, errorFileID int64,
	filename string,
) {
	rtCtx, rtCancel := context.WithTimeout(ctx, 2*time.Second)
	defer rtCancel()
	_ = w.pfc.RealtimePush(rtCtx, pfclient.RealtimePushRequest{
		TenantID: task.TenantID,
		UserID:   task.UserID,
		Event:    "io.task.completed",
		Data: map[string]any{
			"taskId":       task.ID,
			"direction":    task.Direction,
			"profileCode":  task.ProfileCode,
			"format":       task.Format,
			"status":       status,
			"totalRows":    totalRows,
			"successRows":  successRows,
			"failedRows":   failedRows,
			"resultFileId": resultFileID,
			"errorFileId":  errorFileID,
			"filename":     filename,
		},
	})

	_ = w.pfc.AuditRecord(ctx, pfclient.AuditEvent{
		TenantID: task.TenantID,
		Service:  "svc-io",
		Actor:    task.Actor,
		Action:   fmt.Sprintf("io.%s.%s", task.Direction, status),
		Target:   fmt.Sprintf("task:%d", task.ID),
		Detail: fmt.Sprintf(
			"profile=%s format=%s total=%d success=%d failed=%d resultFileId=%d errorFileId=%d",
			task.ProfileCode, task.Format, totalRows, successRows, failedRows, resultFileID, errorFileID,
		),
	})
}

func sanitizeFilename(name string) string {
	s := strings.TrimSpace(name)
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "\\", "/")
	s = path.Base(s)
	if s == "." || s == "/" || s == ".." {
		return ""
	}
	repl := strings.NewReplacer("\r", "", "\n", "", "\"", "", ":", "_")
	return repl.Replace(s)
}

func truncateStr(s string, maxRunes int) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return string(r[:maxRunes])
}
