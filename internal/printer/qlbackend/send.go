package qlbackend

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/deervery/raku-sika-hub/internal/printer/qlraster"
)

// Outcome is how a job ended, as far as the printer told us.
type Outcome string

const (
	// OutcomePrinted: the printer reported every label as printed.
	OutcomePrinted Outcome = "printed"
	// OutcomeFailed: the printer reported a problem, or stopped answering
	// part-way through. The label may not have come out.
	OutcomeFailed Outcome = "failed"
	// OutcomeUnconfirmed: the printer did not confirm all labels. Never
	// replay raster data on the strength of a missing notification.
	OutcomeUnconfirmed Outcome = "unconfirmed"
	// OutcomeCanceled: CUPS canceled the job while it was being sent.
	OutcomeCanceled Outcome = "canceled"
)

// Result is what the backend reports for one job. raku-sika-hub reads it to
// tell the tablet what really happened.
type Result struct {
	JobID           string    `json:"jobId"`
	Outcome         Outcome   `json:"outcome"`
	Message         string    `json:"message"`
	Reasons         []string  `json:"reasons,omitempty"`
	Pages           int       `json:"pages"`
	Completed       int       `json:"completed"`
	SilentAfterSend bool      `json:"silentAfterSend,omitempty"`
	Muted           bool      `json:"muted,omitempty"`
	FinishedAt      time.Time `json:"finishedAt"`
}

// problemReasons are every printer-state-reason this backend sets, so that a
// successful job can clear whatever an earlier one left behind.
var problemReasons = []string{"media-empty-error", "media-jam-error", "media-needed-error", "cover-open-error", "other-error"}

// Sender sends one job and follows it to the end.
type Sender struct {
	// Log receives the lines CUPS reads from a backend's stderr
	// ("INFO: ...", "ERROR: ...", "STATE: ...").
	Log io.Writer
	// PreflightTimeout bounds the wait for the answer to a status request.
	PreflightTimeout time.Duration
	// BusyRetries is how often to ask again while the printer says it is busy.
	BusyRetries int
	// PerPageTimeout is how long each label may take to be reported printed.
	PerPageTimeout time.Duration
	// CoolingTimeout is how much longer to wait when the printer stops to
	// cool its head.
	CoolingTimeout time.Duration
	// WriteTimeout bounds each write; a printer that takes no data at all
	// must not hang the queue.
	WriteTimeout time.Duration
	// SettleTimeout bounds the wait for the printer's last notification
	// after the final label.
	SettleTimeout time.Duration
	// Sleep is time.Sleep, replaceable in tests.
	Sleep func(time.Duration)

	// started is when Send began, so that each logged frame carries how far
	// into the job it came.
	started time.Time
	guard   silenceGuard
}

// NewSender returns a Sender with the timeouts used in production.
func NewSender(log io.Writer) *Sender {
	return &Sender{
		Log:              log,
		PreflightTimeout: 2 * time.Second,
		BusyRetries:      5,
		PerPageTimeout:   20 * time.Second,
		CoolingTimeout:   3 * time.Minute,
		WriteTimeout:     15 * time.Second,
		SettleTimeout:    1500 * time.Millisecond,
		Sleep:            time.Sleep,
	}
}

var (
	// Invalidate + initialize. The QL-800 series needs 400 bytes of 0x00 to
	// leave whatever it was parsing (Raster Command Reference); with fewer, a
	// printer still inside a half-received job can read the rest of the reset
	// as raster data.
	cmdReset         = append(make([]byte, qlraster.InvalidateBytes), 0x1B, 0x40)
	cmdStatusRequest = []byte{0x1B, 0x69, 0x53}
)

type writeDeadliner interface {
	SetWriteDeadline(time.Time) error
}

// Send prints data on dev and closes dev when done. dev must return the
// printer's status frames from Read.
func (s *Sender) Send(ctx context.Context, dev io.ReadWriteCloser, job Job, data []byte) Result {
	s.started = time.Now()
	frames := make(chan Status, 64)
	go readFrames(dev, frames)
	defer func() {
		dev.Close()
		for range frames { // let the reader finish
		}
	}()

	res := Result{Pages: job.Pages}

	// 1. Ask before sending. Anything the printer still had queued from an
	// earlier job is read off first, so that an old error notification is not
	// taken for the answer to this request.
	s.drainFor(frames, 150*time.Millisecond, time.Second)
	s.info("プリンタの状態を確認しています")
	reply, answered, err := s.preflight(dev, frames)
	if answered {
		s.debugFrame(reply)
	}
	if err != nil {
		return s.fail(res, "プリンタにデータを送れません。電源と USB ケーブルを確認してください。", "other-error", err)
	}
	if answered {
		ps := reply.Problems()
		if !job.Media.Known {
			// The job does not ask for the roll to be checked (a station
			// using rolls the printer does not recognise), so the printer
			// saying the roll does not match is no reason to refuse it.
			ps = dropReason(ps, "media-needed-error")
		}
		if len(ps) > 0 {
			return s.failProblems(res, ps)
		}
		if p, bad := reply.MediaMismatch(job.Media); bad {
			return s.failProblems(res, []Problem{p})
		}
		// Only a clean preflight clears the latch left by an earlier job.
		if err := s.guard.clear(); err != nil {
			s.debugf("cannot clear silence guard: %v", err)
		}
		if reply.TwoColorRoll() && !job.TwoColor {
			if two, err := ToTwoColor(data); err != nil {
				fmt.Fprintf(s.Log, "DEBUG: %v\n", err)
			} else {
				data = two
				s.info("赤黒 2 色のロールなので、2 色印刷モードで送ります")
			}
		}
	} else {
		if s.guard.active() {
			return s.fail(res, "前回の印刷中にプリンタの応答が途切れ、まだ戻っていません。今回は印刷データを送りませんでした。排紙とロールを確認し、"+powerCycleOnly+"印刷キューも確認してください。", "other-error", nil)
		}
		// The printer takes data but answers nothing. It still prints in this
		// state (office, 2026-09-25), so send anyway; the result is then
		// reported as unconfirmed rather than printed.
		res.Muted = true
		s.info("プリンタが状態の問い合わせに応答しません。印刷は続けます")
	}

	// 2. Send, collecting notifications as they come. From here on, a
	// failure also clears whatever of the job the printer has buffered:
	// otherwise it could print once the cause is fixed (cover closed),
	// after the tablet was already told the job failed.
	abort := func(r Result) Result {
		_ = s.writeAll(dev, cmdReset)
		s.drain(frames)
		return r
	}
	s.info("印刷データを送っています")
	if err := s.write(ctx, dev, data); err != nil {
		if ctx.Err() != nil {
			return s.cancel(dev, res)
		}
		return abort(s.fail(res, "プリンタが印刷データを受け取りません。"+checkRoll+powerCycleOnly+"再送信してください。", "other-error", err))
	}
	s.debugf("sent %d bytes", len(data))

	// 3. Wait for the printer to report every label. Each label gets its own
	// PerPageTimeout, restarted when the one before it is reported: a single
	// window of Pages x PerPageTimeout let a printer that stopped on the first
	// of 3 labels go unnoticed for a full minute, past the point where hub
	// stops waiting, so the tablet never heard of the failure (siknue,
	// 2026-10-07 14:53, job 1552).
	heard := false
	timeout := time.NewTimer(s.PerPageTimeout)
	defer timeout.Stop()
	for res.Completed < job.Pages {
		select {
		case st, ok := <-frames:
			if !ok {
				return abort(s.fail(res, "印刷中にプリンタとの接続が切れました。プリンタが起動し終わるのを待ち、電源と USB ケーブルを確認してから、ラベルを確かめて再送信してください。", "other-error", nil))
			}
			heard = true
			s.debugFrame(st)
			switch st.Type {
			case TypePrintingCompleted:
				res.Completed++
				timeout.Reset(s.PerPageTimeout)
			case TypeErrorOccurred:
				ps := st.Problems()
				if len(ps) == 0 {
					// The printer stopped the job without saying why in the
					// error bits (hakodate, 2026-09-27/28: its screen said
					// 「ロール種類と印刷データが合わない」). Its screen says more.
					ps = []Problem{{Message: fmt.Sprintf("プリンタがエラーを報告しました（コード %02x%02x）。プリンタの画面の表示とロールを確認してください。", st.Err1, st.Err2), Reason: "other-error"}}
				}
				return s.failMidJob(dev, frames, res, ps)
			case TypeNotification:
				switch st.Notification {
				case NotifyCoolingStarted:
					// The printer pauses by itself; give it time instead of
					// calling the job lost.
					timeout.Reset(s.CoolingTimeout)
					s.info("プリンタがヘッドを冷やしています。しばらくすると印刷を続けます")
				case NotifyCoolingFinished:
					timeout.Reset(s.PerPageTimeout)
					s.info("印刷を続けています")
				}
			case TypeTurnedOff:
				return abort(s.fail(res, "印刷中にプリンタの電源が切れました。ラベルを確かめてから再送信してください。", "other-error", nil))
			default:
				if ps := st.Problems(); len(ps) > 0 {
					return s.failMidJob(dev, frames, res, ps)
				}
			}
		case <-timeout.C:
			if res.Muted && !heard {
				res.Outcome = OutcomeUnconfirmed
				res.Message = "印刷データは送りましたが、プリンタが応答しないため印刷できたか確認できません。ラベルが出ていなければ、" + checkRoll + powerCycleOnly + "再送信してください。"
				s.info(res.Message)
				return res
			}
			// Before calling the job lost, ask the printer how it is.
			// Whether it still answers tells a slow or dropped notification
			// apart from a printer that has stopped talking (siknue
			// 2026-10-06 20:02, hakodate 14:21: neither was recorded,
			// because CUPS keeps no DEBUG lines).
			pr := s.probe(dev, frames, job.Pages-res.Completed)
			res.Completed = min(job.Pages, res.Completed+pr.completed)
			if res.Completed == job.Pages {
				s.info("印刷完了の知らせが遅れて届きました")
				continue
			}
			if pr.answered {
				if ps := pr.reply.Problems(); len(ps) > 0 {
					return abort(s.failProblems(res, ps))
				}
			}
			if pr.completed > 0 {
				// A real completion restarts the per-label clock, even if it
				// arrived during the probe. Never send the raster again.
				timeout.Reset(s.PerPageTimeout)
				continue
			}
			res.Outcome = OutcomeUnconfirmed
			res.SilentAfterSend = !pr.answered
			if res.SilentAfterSend {
				if err := s.guard.set(); err != nil {
					s.debugf("cannot record silence guard: %v", err)
				}
			}
			res.Message = noCompletionMessage(job.Pages, res.Completed, pr.answered)
			s.info(res.Message)
			return abort(res)
		case <-ctx.Done():
			return s.cancel(dev, res)
		}
	}

	// Read what the printer still has to say — normally its return to
	// "receiving" — so that nothing is left unread. Unread notifications are
	// what put the printer into the state where it answers nothing.
	settle := time.NewTimer(s.SettleTimeout)
	defer settle.Stop()
drain:
	for {
		select {
		case st, ok := <-frames:
			if !ok {
				s.debugf("settle: device closed")
				break drain
			}
			s.debugFrame(st)
			if st.Type == TypePhaseChange && st.Phase == 0x00 {
				break drain
			}
		case <-settle.C:
			s.debugf("settle: no return to receiving within %v", s.SettleTimeout)
			break drain
		}
	}

	res.Outcome = OutcomePrinted
	res.Muted = false
	res.Message = "印刷しました。"
	fmt.Fprintf(s.Log, "STATE: -%s\n", strings.Join(problemReasons, ","))
	s.info(res.Message)
	return res
}

// powerCycleOnly is how the tablet says to restart the printer. Staff who
// were only told to restart switched off the station too, at the same power
// strip (siknue, 2026-10-05 12:02 and 2026-10-06 20:03); hakodate restarted
// only the printer and printed again 80 seconds later (2026-10-06 14:22).
const powerCycleOnly = "プリンタの電源だけを入れ直し（タブレットの電源は切らないでください）、プリンタが起動してから"

// checkRoll comes before powerCycleOnly wherever the printer has stopped
// answering. A roll that runs out can leave the printer silent instead of
// reporting the end of the roll: siknue, 2026-11-20 19:36 (job 2882), about
// 363 labels after the last roll change, where a roll lasts about 400. The
// printer sent only a communication error (err2 0x04) and then nothing, so
// the tablet never mentioned the roll; staff tried again for 48 minutes and
// switched off the station before restarting the printer.
const checkRoll = "ロールが残っているか確かめ、なくなっていれば交換してから、"

// failMidJob ends a job the printer stopped with an error. After such an
// error the printer can stop answering anything until it is power-cycled:
// office, 2026-10-07, twice after 用紙を送れません; neither a roll change nor
// a USB reset brought it back. So clear its buffer, ask it, and if it stays
// quiet tell staff to restart the printer — fixing the roll alone will not
// get the next label out.
func (s *Sender) failMidJob(dev io.Writer, frames <-chan Status, res Result, ps []Problem) Result {
	_ = s.writeAll(dev, cmdReset)
	s.drain(frames)
	if pr := s.probe(dev, frames, 0); !pr.answered {
		ps = append(ps, Problem{Message: "プリンタが応答しなくなっています。ロールが残っているかも確かめ、直したあと、" + powerCycleOnly + "再送信してください。", Reason: "other-error"})
	}
	return s.failProblems(res, ps)
}

// noCompletionMessage words a job the printer never confirmed. answered is
// whether the printer still replied to a status request afterwards.
func noCompletionMessage(pages, completed int, answered bool) string {
	head := fmt.Sprintf("プリンタから印刷完了の知らせが届きませんでした（%d 枚中 %d 枚）。", pages, completed)
	if answered {
		return head + "ラベルが出ていれば再送信は不要です。印刷キューと排紙を確認し、不足分だけ印刷してください。"
	}
	return head + "プリンタが応答しなくなっています。排紙を確認し、" + checkRoll + powerCycleOnly + "印刷キューを確認して、不足分だけ印刷してください。"
}

type probeResult struct {
	answered  bool
	reply     Status
	completed int // "printing completed" notifications that arrived meanwhile
}

// probe asks a printer that went quiet mid-job for its status, and logs what
// comes back.
func (s *Sender) probe(dev io.Writer, frames <-chan Status, missing int) probeResult {
	var pr probeResult
	if err := s.writeAll(dev, cmdStatusRequest); err != nil {
		s.debugf("probe: status request not sent: %v", err)
		return pr
	}
	t := time.NewTimer(s.PreflightTimeout)
	defer t.Stop()
	for {
		select {
		case st, ok := <-frames:
			if !ok {
				s.debugf("probe: printer disconnected")
				return pr
			}
			s.debugFrame(st)
			switch st.Type {
			case TypePrintingCompleted:
				pr.completed++
				if missing > 0 && pr.completed >= missing {
					return pr
				}
			case TypeReply, TypeErrorOccurred:
				pr.answered, pr.reply = true, st
				s.debugf("probe: printer answered (phase %02x, errors %02x%02x, late completions %d)", st.Phase, st.Err1, st.Err2, pr.completed)
				// A clean status reply can precede a delayed completion.
				// Keep listening within the original probe deadline.
				if missing == 0 || st.Type == TypeErrorOccurred || len(st.Problems()) > 0 {
					return pr
				}
			}
		case <-t.C:
			if !pr.answered {
				s.debugf("probe: no answer within %s (late completions %d)", s.PreflightTimeout, pr.completed)
			}
			return pr
		}
	}
}

// drain reads until the printer has been quiet for a moment, so that a job
// that ends early leaves no notification unread — unread notifications are
// what put the printer into the state where it answers nothing (office,
// 2026-09-25: a job that failed with the cover open and was not drained).
func (s *Sender) drain(frames <-chan Status) {
	s.drainFor(frames, s.SettleTimeout/3, s.SettleTimeout*2)
}

// drainFor reads until the printer has been quiet for quiet, or max passed.
func (s *Sender) drainFor(frames <-chan Status, quiet, max time.Duration) {
	deadline := time.NewTimer(max)
	defer deadline.Stop()
	for {
		idle := time.NewTimer(quiet)
		select {
		case st, ok := <-frames:
			idle.Stop()
			if !ok {
				return
			}
			s.debugFrame(st)
		case <-idle.C:
			return
		case <-deadline.C:
			idle.Stop()
			return
		}
	}
}

// preflight resets the printer's input and asks for its status. answered is
// false when the printer took the request but sent nothing back in time.
func (s *Sender) preflight(dev io.Writer, frames <-chan Status) (Status, bool, error) {
	if err := s.writeAll(dev, append(append([]byte{}, cmdReset...), cmdStatusRequest...)); err != nil {
		return Status{}, false, err
	}
	for attempt := 0; ; attempt++ {
		st, ok := s.awaitReply(frames)
		if !ok {
			return Status{}, false, nil
		}
		if !st.Busy() || attempt >= s.BusyRetries {
			return st, true, nil
		}
		s.Sleep(time.Second)
		if err := s.writeAll(dev, cmdStatusRequest); err != nil {
			return Status{}, false, err
		}
	}
}

func (s *Sender) awaitReply(frames <-chan Status) (Status, bool) {
	t := time.NewTimer(s.PreflightTimeout)
	defer t.Stop()
	for {
		select {
		case st, ok := <-frames:
			if !ok {
				return Status{}, false
			}
			// A printer in an error state answers the status request with
			// "error occurred" instead of "reply" (office, cover open).
			if st.Type == TypeReply || st.Type == TypeErrorOccurred {
				return st, true
			}
		case <-t.C:
			return Status{}, false
		}
	}
}

// write sends data in chunks so that a cancel is noticed between them.
func (s *Sender) write(ctx context.Context, dev io.Writer, data []byte) error {
	const chunk = 16 << 10
	for off := 0; off < len(data); off += chunk {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := min(off+chunk, len(data))
		if err := s.writeAll(dev, data[off:end]); err != nil {
			return err
		}
	}
	return nil
}

func (s *Sender) writeAll(dev io.Writer, b []byte) error {
	if d, ok := dev.(writeDeadliner); ok && s.WriteTimeout > 0 {
		_ = d.SetWriteDeadline(time.Now().Add(s.WriteTimeout))
	}
	_, err := dev.Write(b)
	return err
}

func (s *Sender) cancel(dev io.Writer, res Result) Result {
	// Drop whatever part of the job the printer has buffered, so the next
	// job starts from a clean state.
	_ = s.writeAll(dev, cmdReset)
	res.Outcome = OutcomeCanceled
	res.Message = "印刷を取り消しました。"
	s.info(res.Message)
	return res
}

func (s *Sender) failProblems(res Result, ps []Problem) Result {
	res.Outcome = OutcomeFailed
	res.Message = joinMessages(ps)
	seen := map[string]bool{}
	for _, p := range ps {
		if !seen[p.Reason] {
			seen[p.Reason] = true
			res.Reasons = append(res.Reasons, p.Reason)
		}
	}
	fmt.Fprintf(s.Log, "STATE: +%s\n", strings.Join(res.Reasons, ","))
	fmt.Fprintf(s.Log, "ERROR: %s\n", res.Message)
	return res
}

func (s *Sender) fail(res Result, message, reason string, cause error) Result {
	if cause != nil {
		fmt.Fprintf(s.Log, "DEBUG: %v\n", cause)
	}
	return s.failProblems(res, []Problem{{Message: message, Reason: reason}})
}

func dropReason(ps []Problem, reason string) []Problem {
	var out []Problem
	for _, p := range ps {
		if p.Reason != reason {
			out = append(out, p)
		}
	}
	return out
}

// debugFrame writes a status frame to the CUPS log as it came from the
// printer, so that what the printer said can be read afterwards.
func (s *Sender) debugFrame(st Status) {
	s.debugf("printer status %x", st.Raw)
}

// debugf writes a DEBUG line stamped with the time since Send began.
func (s *Sender) debugf(format string, args ...any) {
	fmt.Fprintf(s.Log, "DEBUG: "+format+" (+%s)\n", append(args, time.Since(s.started).Round(time.Millisecond))...)
}

func (s *Sender) info(msg string) {
	fmt.Fprintf(s.Log, "INFO: %s\n", msg)
}
