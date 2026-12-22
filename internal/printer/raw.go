package printer

import (
	"fmt"
	"image"
	"image/png"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/deervery/raku-sika-hub/internal/printer/qlbackend"
	"github.com/deervery/raku-sika-hub/internal/printer/qlraster"
)

// Raw printing: the hub encodes the Brother raster itself (qlraster) and hands
// the bytes to a CUPS raw queue, which passes them to the usb backend
// untouched (verified byte-for-byte on office, 2026-09-24).
//
// Why a raw queue rather than a driver: with printer-driver-ptouch the CUPS
// filters shrank labels by 12%, rotated some by 90°, and declared a roll width
// other than 62 mm for most label heights — which the printer refuses with
// 「ロール種類の不一致」. None of those layers exist on a raw queue.
//
// Why CUPS at all rather than writing /dev/usb/lp0: the usb backend is the
// transport that has printed reliably on every station, and keeping CUPS jobs
// means the tablet's queue view, cancel and 再送信 keep working unchanged.
//
// The path is chosen per queue, not by a setting: a queue whose make-and-model
// is CUPS's "Local Raw Printer" can only mean the site was switched to raw
// (raku-sika-ops switch-printer-backend.sh --to raw). Any other queue keeps
// the existing driver path, so one binary serves every station.

// rawQueueMakeAndModel is what CUPS reports for a queue created with -m raw.
const rawQueueMakeAndModel = "local raw printer"

// isRawQueue reports whether `lpoptions -p <queue>` describes a raw queue.
func isRawQueue(lpoptionsOutput string) bool {
	const key = "printer-make-and-model="
	i := strings.Index(lpoptionsOutput, key)
	if i < 0 {
		return false
	}
	v := lpoptionsOutput[i+len(key):]
	if strings.HasPrefix(v, "'") {
		if end := strings.Index(v[1:], "'"); end >= 0 {
			v = v[1 : end+1]
		}
	} else if sp := strings.IndexByte(v, ' '); sp >= 0 {
		v = v[:sp]
	}
	return strings.EqualFold(strings.TrimSpace(v), rawQueueMakeAndModel)
}

func readQueueIsRaw(printerName string) bool {
	out, err := exec.Command("lpoptions", "-p", printerName).CombinedOutput()
	if err != nil {
		return false
	}
	return isRawQueue(string(out))
}

// rawSupportedModel limits raw printing to the models qlraster is verified
// against. Sending QL-800 series raster to anything else would print garbage
// or wedge the printer, so an unknown model is refused instead.
func rawSupportedModel(model string) bool {
	switch model {
	case "QL-800", "QL-820NWB":
		return true
	}
	return false
}

// printRaw encodes the rendered label and submits it to the raw queue.
func (b *Brother) printRaw(status PrinterStatus, pngPath string, copies int, timings ...*printTiming) (PrintResult, error) {
	timing := firstTiming(timings)
	if !rawSupportedModel(status.Model) {
		return PrintResult{}, fmt.Errorf(
			"PRINTER_ERROR: raw 印刷は QL-800 / QL-820NWB のみ対応しています。キュー名 %q から機種を判別できません",
			status.SelectedName)
	}

	img, err := decodePNG(pngPath)
	if err != nil {
		return PrintResult{}, fmt.Errorf("PRINTER_ERROR: ラベル画像を読めません: %s", err)
	}
	pages := make([]image.Image, copies)
	for i := range pages {
		pages[i] = img
	}
	data, err := qlraster.EncodePages(pages, qlraster.Continuous62, qlraster.Options{Cut: true, NoMediaCheck: b.noRollCheck})
	if err != nil {
		return PrintResult{}, fmt.Errorf("PRINTER_ERROR: ラスタの生成に失敗しました: %s", err)
	}

	f, err := os.CreateTemp("", "label-*.ql")
	if err != nil {
		return PrintResult{}, fmt.Errorf("PRINTER_ERROR: 一時ファイルを作れません: %s", err)
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		f.Close()
		return PrintResult{}, fmt.Errorf("PRINTER_ERROR: 一時ファイルに書けません: %s", err)
	}
	if err := f.Close(); err != nil {
		return PrintResult{}, fmt.Errorf("PRINTER_ERROR: 一時ファイルに書けません: %s", err)
	}

	b.logger.Info("raw print: printer=%q model=%s copies=%d size=%dx%d bytes=%d roll_check=%t",
		status.SelectedName, status.Model, copies, img.Bounds().Dx(), img.Bounds().Dy(), len(data), !b.noRollCheck)

	// -o raw: no filters at all; the bytes reach the backend as written.
	submitted := time.Now()
	out, err := exec.Command("lp", "-d", status.SelectedName, "-o", "raw", f.Name()).CombinedOutput()
	b.logger.Info("lp output (raw label print, printer=%q): %s", status.SelectedName, strings.TrimSpace(string(out)))
	if err != nil {
		return PrintResult{}, classifyLpError(string(out), status)
	}
	timing.mark("spool-submitted", "accepted")
	jobID := parseSubmittedJobID(string(out))
	if jobID == "" {
		if usesQLBackend(status.DeviceURI) {
			return unknownPrint(PrintResult{}, "受付番号を確認できません。排紙と印刷キューを確認してください。"), nil
		}
		return PrintResult{State: "done", Message: "印刷ジョブを送信しました。"}, nil
	}
	result, err := b.verifySubmittedJob(status.SelectedName, jobID, rawConfirmWait(status.DeviceURI, copies))
	timing.mark("queue-verified", "returned")
	if usesQLBackend(status.DeviceURI) {
		result.JobID, result.QLStart, result.Expected = jobID, submitted, copies
	}
	if err != nil {
		return result, err
	}
	b.logger.Info("raw print state: job=%s state=%s printer_state=%s", result.JobID, result.State, result.PrinterState)
	if result.State == "done" && usesQLBackend(status.DeviceURI) {
		return b.confirmWithPrinter(result, timing)
	}
	if result.State == "pending" && result.JobID != "" && usesQLBackend(status.DeviceURI) {
		go b.followPendingResult(result.JobID, pendingFollowLimit(copies))
	}
	return result, nil
}

// maxQLConfirmWait caps how long one print request may hold the tablet.
// Past it the request answers "pending", as it did before rakuql.
const maxQLConfirmWait = 60 * time.Second

// rawConfirmWait is how long printRaw waits for a job to leave the queue
// before answering the tablet.
//
// A rakuql job reaches its own verdict — printed, or failed with a reason —
// only after the printer reports every label or the per-label timeout runs
// out. hub used to stop waiting after 12 s, well before that 20 s timeout, so
// a printer that took the data but never confirmed it showed up on the tablet
// as 印刷中です／そのままお待ちください, and the failure that followed was
// never shown (siknue, 2026-10-05, job 1482). The staff power-cycled the
// station instead. A healthy label still returns in a few seconds: the wait
// ends as soon as the job leaves the queue.
func rawConfirmWait(deviceURI string, copies int) time.Duration {
	const queued = 12 * time.Second
	if !usesQLBackend(deviceURI) {
		return queued
	}
	s := qlbackend.NewSender(nil)
	// rakuql gives each label PerPageTimeout from the one before it, then
	// probes the printer (a second status wait after the check before
	// sending). The labels it did print took qlLabelTime each.
	w := 2*s.PreflightTimeout + s.WriteTimeout + s.PerPageTimeout + time.Duration(max(copies, 1)-1)*qlLabelTime + 5*time.Second
	return max(queued, min(w, maxQLConfirmWait))
}

// qlLabelTime is a generous time for one label on a QL-820NWB (siknue,
// 2026-10-07: 6 pet labels in 16 s, 3 in 8 s).
const qlLabelTime = 5 * time.Second

// qlResultDir is where the rakuql backend leaves its per-job results.
var qlResultDir = qlbackend.ResultDir

// qlBackendWrapper is the CUPS backend raku-sika-ops installs for rakuql://.
var qlBackendWrapper = "/usr/lib/cups/backend/" + qlbackend.Scheme

// usesQLBackend reports whether the queue sends through raku-sika-hub's own
// CUPS backend, which follows each job until the printer confirms it.
func usesQLBackend(deviceURI string) bool {
	u, err := url.Parse(deviceURI)
	return err == nil && u.Scheme == qlbackend.Scheme
}

// confirmWithPrinter replaces "the job left the CUPS queue" — which is all a
// CUPS job state can say — with what the printer itself reported.
func (b *Brother) confirmWithPrinter(result PrintResult, timings ...*printTiming) (PrintResult, error) {
	timing := firstTiming(timings)
	number := result.JobID[strings.LastIndex(result.JobID, "-")+1:]
	var (
		res qlbackend.Result
		ok  bool
		err error
	)
	// The backend writes its result before it exits and CUPS only then drops
	// the job, so the file is normally already there.
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(200 * time.Millisecond) {
		res, ok, err = qlbackend.ReadResult(qlResultDir, number)
		if ok || err != nil || time.Now().After(deadline) {
			break
		}
	}
	if err != nil || !ok || !result.MatchesVerdict(res, time.Now()) {
		b.logger.Warn("no matching printer result for job %s (err=%v)", result.JobID, err)
		return unknownPrint(result, "プリンタの完了通知を確認できません。排紙と印刷キューを確認してください。"), nil
	}
	result.Verdict = &res
	b.logger.Info("printer result: job=%s outcome=%s completed=%d/%d message=%s", result.JobID, res.Outcome, res.Completed, res.Pages, res.Message)
	switch res.Outcome {
	case qlbackend.OutcomePrinted:
		timing.mark("printer-confirmed", "reported-printed")
		result.Message = "印刷しました。"
		return result, nil
	case qlbackend.OutcomeUnconfirmed:
		return unknownPrint(result, res.Message), nil
	case qlbackend.OutcomeCanceled:
		return result, fmt.Errorf("PRINTER_ERROR: 印刷が取り消されました。")
	default:
		if isPaperReason(res.Reasons) {
			return result, fmt.Errorf("PRINTER_PAPER_ERROR: %s", res.Message)
		}
		return result, fmt.Errorf("PRINTER_ERROR: %s", res.Message)
	}
}

// MatchesVerdict rejects stale result files after CUPS number reuse.
func (r PrintResult) MatchesVerdict(v qlbackend.Result, now time.Time) bool {
	return !r.QLStart.IsZero() && v.JobID == jobNumber(r.JobID) &&
		!v.FinishedAt.Before(r.QLStart) && !v.FinishedAt.After(now) &&
		r.Expected > 0 && v.Pages == r.Expected && v.Completed >= 0 && v.Completed <= v.Pages &&
		(v.Outcome != qlbackend.OutcomePrinted || v.Completed == v.Pages)
}

func unknownPrint(r PrintResult, message string) PrintResult {
	r.State = "pending"
	r.Message = message
	r.Diagnosis = &Diagnosis{Code: DiagPrintUnconfirmed, Blocking: true, Title: "印刷できたか確認できません", Detail: message,
		Action: "そのまま再送せず、排紙と印刷キューを確認し、不足分だけ印刷してください。"}
	return r
}

func isPaperReason(reasons []string) bool {
	for _, r := range reasons {
		switch r {
		case "media-empty-error", "media-needed-error", "media-jam-error", "cover-open-error":
			return true
		}
	}
	return false
}

// testPrintRaw prints a small real label: plain text would reach a raw queue
// as bytes the printer cannot interpret.
func (b *Brother) testPrintRaw(status PrinterStatus) error {
	if b.renderer == nil {
		return fmt.Errorf("PRINTER_ERROR: ラベルレンダラが初期化されていません。" +
			"日本語フォントをインストールしてください: sudo apt-get install fonts-noto-cjk")
	}
	data := BuildLabelDataFromMap("pet", 1, map[string]string{
		"productName":        "テスト印刷",
		"productQuantity":    "-",
		"deadlineDate":       time.Now().Format("2006-01-02 15:04"),
		"storageTemperature": "RakuSika Hub",
	}, "")
	result, err := b.renderer.Render(data)
	if err != nil {
		return fmt.Errorf("PRINTER_ERROR: テストラベルの生成に失敗しました: %s", err)
	}
	defer os.Remove(result.Path)
	_, err = b.printRaw(status, result.Path, 1)
	return err
}

func decodePNG(path string) (image.Image, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return png.Decode(f)
}
