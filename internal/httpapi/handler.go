package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/deervery/raku-sika-hub/internal/logging"
	"github.com/deervery/raku-sika-hub/internal/netadmin"
	"github.com/deervery/raku-sika-hub/internal/printer"
	"github.com/deervery/raku-sika-hub/internal/printer/qlbackend"
	"github.com/deervery/raku-sika-hub/internal/scale"
)

// ScannerClient is the interface for the barcode scanner.
type ScannerClient interface {
	Connected() bool
	DevicePath() string
	Consume() (value string, scannedAt string, ok bool)
}

// Broadcaster sends messages to all connected WebSocket clients.
type Broadcaster interface {
	Broadcast(msg any)
}

// PrintRequest is the JSON body for POST /printer/print and /printer/preview.
type PrintRequest struct {
	ReceiptID         string            `json:"receiptId,omitempty"`
	ExperienceTraceID string            `json:"experienceTraceId,omitempty"`
	Template          string            `json:"template"`
	Copies            int               `json:"copies"`
	Data              map[string]string `json:"data"`
}

// Handler holds references to all service components.
type Handler struct {
	lookups     printLookups
	scaleClient *scale.Client
	printer     *printer.Brother
	scanner     ScannerClient
	broadcaster Broadcaster
	logger      *logging.Logger
	version     string
	commit      string
	buildDate   string
	assetsDir   string
	network     *netadmin.Manager
}

// NewHandler creates a Handler.
func NewHandler(
	scaleClient *scale.Client,
	prn *printer.Brother,
	scanner ScannerClient,
	broadcaster Broadcaster,
	logger *logging.Logger,
	version, commit, buildDate, assetsDir string,
) *Handler {
	return &Handler{
		scaleClient: scaleClient,
		printer:     prn,
		scanner:     scanner,
		broadcaster: broadcaster,
		logger:      logger,
		version:     version,
		commit:      commit,
		buildDate:   buildDate,
		assetsDir:   assetsDir,
		network:     netadmin.NewManager(),
	}
}

// HandleHealth handles GET /health.
func (h *Handler) HandleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	status, err := h.printer.Status()
	printerConnected := err == nil && status.Ready()
	printerName := ""
	printerModel := ""
	if err == nil {
		printerName = status.SelectedName
		printerModel = status.Model
	}

	scannerConnected := false
	scannerDevice := ""
	if h.scanner != nil {
		scannerConnected = h.scanner.Connected()
		scannerDevice = h.scanner.DevicePath()
	}

	resp := HealthResponse{
		Status: "ok",
		Scale: ScaleHealth{
			Connected: h.scaleClient.Connected(),
			Port:      h.scaleClient.PortName(),
		},
		Printer: PrinterHealth{
			Connected:    printerConnected,
			Name:         printerName,
			Model:        printerModel,
			State:        status.CUPSState,
			DeviceURI:    status.DeviceURI,
			BackendReady: status.BackendReady,
			BackendError: status.BackendError,
			Transport:    printerTransport(status),
		},
		Scanner: ScannerHealth{
			Connected: scannerConnected,
			Device:    scannerDevice,
		},
	}
	writeJSON(w, http.StatusOK, resp)
}

// HandleWSStatus handles GET /ws/status as an HTTP snapshot endpoint.
// This endpoint is always available, even when ENABLE_WEBSOCKET=false.
func (h *Handler) HandleWSStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	status, err := h.printer.Status()
	if err != nil {
		h.logger.Warn("printer status snapshot failed: %v", err)
	}

	resp := WSStatusResponse{
		Connected:         h.scaleClient.Connected(),
		Port:              h.scaleClient.PortName(),
		PrinterConnected:  err == nil && printerReadyForStatus(status),
		ConfiguredPrinter: status.ConfiguredName,
		SelectedPrinter:   status.SelectedName,
		SelectedModel:     status.Model,
		PrinterSource:     status.Source,
		AvailablePrinters: status.Available,
	}
	writeJSON(w, http.StatusOK, resp)
}

// HandleVersion handles GET /version.
func (h *Handler) HandleVersion(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, VersionResponse{
		Version:   h.version,
		Commit:    h.commit,
		BuildDate: h.buildDate,
		Features:  hubFeatures,
	})
}

// HandleScaleWeigh handles POST /scale/weigh.
func (h *Handler) HandleScaleWeigh(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if !h.scaleClient.Connected() {
		// Attempt a synchronous reconnect before giving up.
		// tryConnect verifies serial communication (up to commandTimeout=3s).
		h.scaleClient.TryConnect()
	}
	if !h.scaleClient.Connected() {
		writeError(w, http.StatusServiceUnavailable, "SCALE_NOT_CONNECTED",
			"スケールが接続されていません。USBケーブルを確認してください。")
		return
	}

	// Use a variable to capture the last progress state for the response.
	var lastRetry, lastMaxRetry int
	var weighingInProgress bool

	result, err := h.scaleClient.Weigh(r.Context(), func(retry, maxRetry int) {
		lastRetry = retry
		lastMaxRetry = maxRetry
		weighingInProgress = true
	})
	if err != nil {
		// If we got progress updates and the error is UNSTABLE, return weighing status
		// with the last unstable reading so the frontend can use it.
		if weighingInProgress && strings.Contains(err.Error(), "UNSTABLE") {
			resp := WeighingResponse{
				Status:   "weighing",
				Retry:    lastRetry,
				MaxRetry: lastMaxRetry,
			}
			if result != nil {
				resp.Value = result.Value
				resp.Unit = result.Unit
			}
			writeJSON(w, http.StatusOK, resp)
			return
		}
		code, message := classifyScaleError(err)
		writeError(w, http.StatusInternalServerError, code, message)
		return
	}

	writeJSON(w, http.StatusOK, WeighResponse{
		Status: "ok",
		Value:  result.Value,
		Unit:   result.Unit,
		Stable: result.Stable,
	})
}

// HandleScaleTare handles POST /scale/tare.
func (h *Handler) HandleScaleTare(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Weigh already does this (handler.go の HandleScaleWeigh)。風袋・ゼロだけ
	// 自己回復しないと、watchdog が一瞬切断扱いにした直後に押されたときだけ
	// 503 になる。同じ扱いに揃える。
	if !h.scaleClient.Connected() {
		h.scaleClient.TryConnect()
	}
	if !h.scaleClient.Connected() {
		writeError(w, http.StatusServiceUnavailable, "SCALE_NOT_CONNECTED",
			"スケールが接続されていません。USBケーブルを確認してください。")
		return
	}

	if err := h.scaleClient.Tare(r.Context()); err != nil {
		code, message := classifyScaleError(err)
		writeError(w, http.StatusInternalServerError, code, message)
		return
	}
	writeJSON(w, http.StatusOK, SuccessResponse{Status: "ok"})
}

// HandleScaleZero handles POST /scale/zero.
func (h *Handler) HandleScaleZero(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if !h.scaleClient.Connected() {
		h.scaleClient.TryConnect()
	}
	if !h.scaleClient.Connected() {
		writeError(w, http.StatusServiceUnavailable, "SCALE_NOT_CONNECTED",
			"スケールが接続されていません。USBケーブルを確認してください。")
		return
	}

	if err := h.scaleClient.Zero(r.Context()); err != nil {
		code, message := classifyScaleError(err)
		writeError(w, http.StatusInternalServerError, code, message)
		return
	}
	writeJSON(w, http.StatusOK, SuccessResponse{Status: "ok"})
}

// HandlePrinterPrint handles POST /printer/print.
func (h *Handler) HandlePrinterPrint(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req PrintRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_REQUEST", "JSONパースエラー。正しいJSON形式で送信してください。")
		return
	}

	labelData, httpStatus, errBody := h.validateAndBuildLabelData(req)
	if errBody != nil {
		writeJSON(w, httpStatus, errBody)
		return
	}

	if req.ReceiptID != "" {
		if !validLookup.MatchString(req.ReceiptID) {
			writeError(w, http.StatusBadRequest, "INVALID_REQUEST", "印刷受付番号の形式が正しくありません。")
			return
		}
		if status := h.lookups.reserve(req.ReceiptID, labelData.Copies, time.Now()); status != 0 {
			writeError(w, status, "PRINT_NOT_SUBMITTED", "新たに印刷していません。前回の印刷結果と排紙を確認してください。")
			return
		}
	}
	labelData.ExperienceTraceID = req.ExperienceTraceID
	printResult, err := h.printer.PrintLabel(*labelData)
	// The originating page may already have gone away. Record the verdict
	// before writing anything to its connection.
	if req.ReceiptID != "" {
		h.lookups.finish(req.ReceiptID, printResult, time.Now())
	}
	if err != nil {
		code := classifyPrinterError(err)
		writeError(w, http.StatusInternalServerError, code, err.Error())
		h.logger.Warn("print failed: [%s] %s", code, err.Error())
		if h.broadcaster != nil {
			h.broadcaster.Broadcast(map[string]any{
				"type":     "print_progress",
				"status":   "failed",
				"template": labelData.Template,
				"copies":   labelData.Copies,
				"error":    err.Error(),
			})
		}
		return
	}

	resp := SuccessResponse{
		Status:           "ok",
		PrintState:       printResult.State,
		PrinterConfirmed: printResult.State == "done" && printResult.Verdict != nil && printResult.Verdict.Outcome == qlbackend.OutcomePrinted,
		JobID:            printResult.JobID,
		Copies:           labelData.Copies,
		Message:          printResult.Message,
	}
	// "pending" means the job was accepted but never left the queue. Say why,
	// so the operator is not left watching a spinner with no cause named.
	if printResult.Diagnosis != nil {
		resp.Diagnosis = printResult.Diagnosis
	} else if printResult.State == "pending" {
		if snapshot, err := h.printer.QueueSnapshot(); err == nil {
			diagnosis := printer.DiagnoseQueue(snapshot)
			resp.Diagnosis = &diagnosis
		} else {
			h.logger.Warn("diagnosis unavailable after pending print: %v", err)
		}
	}
	writeJSON(w, http.StatusOK, resp)
	if h.broadcaster != nil {
		h.broadcaster.Broadcast(map[string]any{
			"type":     "print_progress",
			"status":   printResult.State,
			"template": labelData.Template,
			"copies":   labelData.Copies,
			"jobId":    printResult.JobID,
			"message":  printResult.Message,
		})
	}
}

// HandlePrinterPreview handles POST /printer/preview.
func (h *Handler) HandlePrinterPreview(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req PrintRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeError(w, http.StatusBadRequest, "INVALID_REQUEST", "JSONパースエラー。")
		return
	}

	labelData, httpStatus, errBody := h.validateAndBuildLabelData(req)
	if errBody != nil {
		writeJSON(w, httpStatus, errBody)
		return
	}

	if !h.printer.CanRenderLabels() {
		writeError(w, http.StatusInternalServerError, "PRINTER_ERROR",
			"ラベルレンダラが初期化されていません。日本語フォントをインストールしてください。")
		return
	}

	imgPath, err := h.printer.RenderLabel(*labelData)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "PRINTER_ERROR",
			"ラベル画像の生成に失敗しました: "+err.Error())
		return
	}
	defer func(path string) {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			h.logger.Warn("preview temp file cleanup failed (%s): %v", path, err)
		}
	}(imgPath)

	w.Header().Set("Content-Type", "image/png")
	http.ServeFile(w, r, imgPath)
}

// HandlePrinterQueue handles GET /printer/queue.
// Returns the CUPS print job queue via `lpstat -o`.
func (h *Handler) HandlePrinterQueue(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		h.handlePrinterQueueGet(w)
	case http.MethodDelete:
		h.handlePrinterQueueDelete(w)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (h *Handler) handlePrinterQueueGet(w http.ResponseWriter) {
	snapshot, err := h.printer.QueueSnapshot()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "PRINTER_ERROR", "印刷キューの確認に失敗しました: "+err.Error())
		return
	}
	jobs := queueJobsFromSnapshot(snapshot)
	message := queueStateMessage(snapshot.QueueState)
	if snapshot.BackendError != "" && len(jobs) > 0 {
		message = "印刷キューが残っていますが、プリンタ送信先に接続できません。キュー削除とプリンタ再起動を確認してください。"
	}
	diagnosis := printer.DiagnoseQueue(snapshot)
	// Best effort: the pending queue is what callers depend on, so a failure to
	// read the completed list must not turn a healthy queue into a 500.
	recent, recentErr := h.printer.RecentJobs(5)
	if recentErr != nil {
		h.logger.Warn("recent print jobs unavailable: %v", recentErr)
	}
	writeJSON(w, http.StatusOK, QueueResponse{
		Status:       "ok",
		Diagnosis:    &diagnosis,
		Printer:      snapshot.PrinterName,
		PrinterState: snapshot.PrinterState,
		DeviceURI:    snapshot.BackendDevice,
		BackendReady: snapshot.BackendReady,
		BackendError: snapshot.BackendError,
		QueueState:   snapshot.QueueState,
		JobCount:     len(jobs),
		Clearable:    len(jobs) > 0,
		Message:      message,
		Jobs:         jobs,
		RecentJobs:   queueJobsFrom(snapshot.PrinterName, recent),
	})
}

func (h *Handler) handlePrinterQueueDelete(w http.ResponseWriter) {
	status, _ := h.printer.Status()
	selectedPrinter := status.SelectedName
	if selectedPrinter == "" {
		writeJSON(w, http.StatusOK, QueueResponse{
			Status:     "ok",
			QueueState: "cleared",
			Jobs:       []QueueJob{},
		})
		return
	}
	out, err := exec.Command("cancel", "-a", selectedPrinter).CombinedOutput()
	if err != nil && strings.TrimSpace(string(out)) != "" {
		writeError(w, http.StatusInternalServerError, "PRINTER_ERROR", "印刷キューの削除に失敗しました: "+strings.TrimSpace(string(out)))
		return
	}
	writeJSON(w, http.StatusOK, QueueResponse{
		Status:       "ok",
		Printer:      selectedPrinter,
		DeviceURI:    status.DeviceURI,
		BackendReady: status.BackendReady,
		BackendError: status.BackendError,
		QueueState:   "cleared",
		JobCount:     0,
		Clearable:    false,
		Message:      "印刷キューを削除しました。",
		Jobs:         []QueueJob{},
	})
}

func queueJobsFromSnapshot(snapshot printer.QueueSnapshot) []QueueJob {
	return queueJobsFrom(snapshot.PrinterName, snapshot.Jobs)
}

func queueJobsFrom(snapshotPrinter string, source []printer.QueueJobStatus) []QueueJob {
	jobs := make([]QueueJob, 0, len(source))
	for _, job := range source {
		printerName := snapshotPrinter
		if printerName == "" {
			printerName = job.ID
			if idx := strings.LastIndex(job.ID, "-"); idx > 0 {
				printerName = job.ID[:idx]
			}
		}
		jobs = append(jobs, QueueJob{
			ID:          job.ID,
			Printer:     strings.ReplaceAll(printerName, "_", " "),
			User:        job.User,
			Size:        job.Size,
			SubmittedAt: job.SubmittedAt,
			State:       job.State,
			AgeSec:      job.AgeSec,
		})
	}
	return jobs
}

// parseLpstatOutput parses `lpstat -o` output.
// Each line: "PrinterName-123  user  1024  Mon 24 Mar 2025 10:30:00"
func parseLpstatOutput(output string) []QueueJob {
	var jobs []QueueJob
	for _, line := range strings.Split(strings.TrimSpace(output), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// Split by whitespace: id, user, size, rest is date
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		id := fields[0]
		// Extract printer name from job id (e.g. "Brother_QL-800-123" → "Brother_QL-800")
		printerName := id
		if idx := strings.LastIndex(id, "-"); idx > 0 {
			printerName = id[:idx]
		}
		user := fields[1]
		size := fields[2]
		submittedAt := strings.Join(fields[3:], " ")

		jobs = append(jobs, QueueJob{
			ID:          id,
			Printer:     strings.ReplaceAll(printerName, "_", " "),
			User:        user,
			Size:        size,
			SubmittedAt: submittedAt,
			State:       "queued",
		})
	}
	return jobs
}

func parsePrinterStateFromLpstat(output string) string {
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "printer ") && strings.Contains(line, " is idle"):
			return "idle"
		case strings.HasPrefix(line, "printer ") && strings.Contains(line, " now printing "):
			return "printing"
		case strings.HasPrefix(line, "プリンター ") && strings.Contains(line, " は待機中"):
			return "idle"
		case strings.HasPrefix(line, "プリンター ") && strings.Contains(line, " を印刷しています"):
			return "printing"
		case strings.HasPrefix(line, "Status:"):
			return strings.TrimSpace(strings.TrimPrefix(line, "Status:"))
		}
	}
	return ""
}

func normalizeQueueState(printerState string, jobCount int) string {
	if jobCount == 0 {
		return "cleared"
	}
	state := strings.TrimSpace(strings.ToLower(printerState))
	switch {
	case state == "printing", strings.Contains(state, "connected to printer"):
		return "printing"
	case state == "idle", state == "disabled", state == "":
		return "stalled"
	default:
		return "queued"
	}
}

func applyQueueJobStates(jobs []QueueJob, queueState string) {
	if len(jobs) == 0 {
		return
	}
	switch queueState {
	case "printing":
		jobs[0].State = "printing"
		for i := 1; i < len(jobs); i++ {
			jobs[i].State = "queued"
		}
	case "stalled":
		for i := range jobs {
			jobs[i].State = "stalled"
		}
	case "queued":
		for i := range jobs {
			jobs[i].State = "queued"
		}
	}
}

func queueStateMessage(queueState string) string {
	switch queueState {
	case "printing":
		return "印刷ジョブは送信済みです。プリンタの排紙完了を待っています。"
	case "stalled":
		return "印刷キューが残っています。プリンタの復帰待ち、またはキュー停滞の可能性があります。"
	case "queued":
		return "印刷ジョブはキューに入っています。状態を確認してください。"
	default:
		return ""
	}
}

// HandlePrinterTest handles POST /printer/test.
func (h *Handler) HandlePrinterTest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if err := h.printer.TestPrint(); err != nil {
		code := classifyPrinterError(err)
		writeError(w, http.StatusInternalServerError, code, err.Error())
		h.logger.Warn("test print failed: [%s] %s", code, err.Error())
		return
	}

	writeJSON(w, http.StatusOK, SuccessResponse{Status: "ok", Message: "テスト印刷完了"})
}

// HandleScannerScan handles GET /scanner/scan.
func (h *Handler) HandleScannerScan(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if h.scanner == nil || !h.scanner.Connected() {
		writeError(w, http.StatusServiceUnavailable, "SCANNER_NOT_CONNECTED",
			"バーコードリーダーが接続されていません")
		return
	}

	value, scannedAt, ok := h.scanner.Consume()
	if !ok {
		writeJSON(w, http.StatusOK, ScanResponse{Status: "ok", Value: nil})
		return
	}

	writeJSON(w, http.StatusOK, ScanResponse{
		Status:    "ok",
		Value:     &value,
		ScannedAt: &scannedAt,
	})
}

func (h *Handler) validateAndBuildLabelData(req PrintRequest) (*printer.LabelData, int, *ErrorBody) {
	if !printer.ValidTemplates[req.Template] {
		return nil, http.StatusBadRequest, &ErrorBody{
			Status:  "error",
			Code:    "INVALID_REQUEST",
			Message: "不明なテンプレート: \"" + req.Template + "\"",
		}
	}

	copies := req.Copies
	if copies < 1 {
		copies = 1
	}
	if copies > printer.MaxCopies {
		return nil, http.StatusBadRequest, &ErrorBody{
			Status:  "error",
			Code:    "INVALID_REQUEST",
			Message: fmt.Sprintf("印刷部数は1〜%dの範囲で指定してください。", printer.MaxCopies),
		}
	}

	req.Data = printer.NormalizeRequestData(req.Data)
	required := printer.RequiredFields(req.Template)
	var missing []string
	for _, f := range required {
		if req.Data[f] == "" {
			missing = append(missing, f)
		}
	}
	if len(missing) > 0 {
		return nil, http.StatusBadRequest, &ErrorBody{
			Status:  "error",
			Code:    "INVALID_REQUEST",
			Message: "必須フィールドが不足しています: " + strings.Join(missing, ", "),
		}
	}

	if !h.printer.CanRenderLabels() {
		return nil, http.StatusInternalServerError, &ErrorBody{
			Status:  "error",
			Code:    "PRINTER_ERROR",
			Message: "ラベルレンダラが初期化されていません。日本語フォントをインストールしてください: sudo apt-get install fonts-noto-cjk",
		}
	}

	data := printer.BuildLabelDataFromMap(req.Template, copies, req.Data, h.assetsDir)
	return &data, 0, nil
}

func printerReadyForStatus(status printer.PrinterStatus) bool {
	return status.Ready()
}

// classifyScaleError maps scale errors to error codes and Japanese messages.
func classifyScaleError(err error) (string, string) {
	msg := err.Error()

	switch {
	case strings.Contains(msg, "not connected"):
		return "SCALE_NOT_CONNECTED",
			"スケールが切断されました。USBケーブルを確認してください。"
	case strings.Contains(msg, "UNSTABLE"):
		return "UNSTABLE",
			"計量値が安定しません。計量台の上の物が動いていないか確認してください。"
	case strings.Contains(msg, "OVERLOAD"):
		return "OVERLOAD",
			"スケールが過負荷状態です。最大計量（60kg）を超える荷物が乗っています。"
	case strings.Contains(msg, "PORT_ERROR"):
		return "PORT_ERROR",
			"シリアルポートエラー。USBケーブルを確認してください。"
	case strings.Contains(msg, "Permission denied"):
		return "PERMISSION_DENIED",
			"シリアルポートのアクセス権限がありません。"
	default:
		return "UNKNOWN_ERROR",
			"予期しないエラーが発生しました: " + msg
	}
}

func classifyPrinterError(err error) string {
	msg := err.Error()
	switch {
	case strings.HasPrefix(msg, "PRINTER_NOT_CONFIGURED:"):
		return "PRINTER_NOT_CONFIGURED"
	case strings.HasPrefix(msg, "PRINTER_PERMISSION_DENIED:"):
		return "PRINTER_PERMISSION_DENIED"
	case strings.HasPrefix(msg, "PRINTER_DISABLED:"):
		return "PRINTER_DISABLED"
	case strings.HasPrefix(msg, "PRINTER_PAPER_ERROR:"):
		return "PRINTER_PAPER_ERROR"
	case strings.HasPrefix(msg, "PRINTER_UNAVAILABLE:"):
		return "PRINTER_UNAVAILABLE"
	default:
		return "PRINTER_ERROR"
	}
}

// printerTransport names how labels reach the printer, for /health.
func printerTransport(status printer.PrinterStatus) string {
	if status.SelectedName == "" {
		return ""
	}
	if status.Raw {
		return "raw"
	}
	return "driver"
}
