package printer

import (
	"fmt"
	"strings"
	"time"

	"github.com/deervery/raku-sika-hub/internal/printer/qlbackend"
)

// A rakuql job can outlast the request that sent it. rawConfirmWait caps the
// wait at maxQLConfirmWait so that the tablet is not held for a minute and a
// half, and a 30-label job takes about 75 s on a QL-820NWB (siknue,
// 2026-12-17, jobs 3663–3667: requested 17:18:09, answered "pending" at
// 17:19:10, printed 30/30 at 17:19:25). Until now nothing read the verdict
// rakuql wrote after that: hub's log had no "printer result:" line for the
// job, and a roll that ran out on label 20 would have reached neither the log
// nor the tablet. followPendingResult keeps reading the result file after
// the answer, and JobResult lets the tablet ask for it.

// pendingFollowPoll is how often followPendingResult looks for the verdict.
var pendingFollowPoll = 2 * time.Second

// pendingFollowLimit bounds how long hub keeps looking for the verdict of a
// job it answered "pending": every label may take the backend's per-label
// timeout, plus the checks around the job and time spent queued behind
// another job.
func pendingFollowLimit(copies int) time.Duration {
	s := qlbackend.NewSender(nil)
	return 2*s.PreflightTimeout + s.WriteTimeout + time.Duration(max(copies, 1))*s.PerPageTimeout + 5*time.Minute
}

// jobNumber returns the CUPS job number in "QUEUE-123", or the id itself
// when it is already a bare number.
func jobNumber(jobID string) string {
	return jobID[strings.LastIndex(jobID, "-")+1:]
}

// followPendingResult waits in the background for the rakuql verdict of a job
// whose request was answered "pending", and logs it the same way
// confirmWithPrinter does, so that the outcome of every job is in hub's log.
func (b *Brother) followPendingResult(jobID string, limit time.Duration) {
	number := jobNumber(jobID)
	deadline := time.Now().Add(limit)
	for {
		res, ok, err := qlbackend.ReadResult(qlResultDir, number)
		if err != nil {
			b.logger.Warn("no printer result for job %s after answering pending (err=%v)", jobID, err)
			return
		}
		if ok {
			b.logger.Info("printer result: job=%s outcome=%s completed=%d/%d message=%s reported=after-reply",
				jobID, res.Outcome, res.Completed, res.Pages, res.Message)
			if res.Outcome != qlbackend.OutcomePrinted {
				b.logger.Warn("print failed after reply: job=%s outcome=%s completed=%d/%d reasons=%s message=%s",
					jobID, res.Outcome, res.Completed, res.Pages, strings.Join(res.Reasons, ","), res.Message)
			}
			return
		}
		if time.Now().After(deadline) {
			b.logger.Warn("no printer result for job %s within %s of answering pending", jobID, limit.Round(time.Second))
			return
		}
		time.Sleep(pendingFollowPoll)
	}
}

// JobResult returns what the printer reported for a rakuql job, for the
// tablet to ask about a job it was told is still pending. ok is false while
// the job is still printing, and for jobs that did not go through rakuql or
// whose result is gone (results live in /run and are pruned to the latest
// few hundred).
func (b *Brother) JobResult(jobID string) (qlbackend.Result, bool, error) {
	number := jobNumber(strings.TrimSpace(jobID))
	res, ok, err := qlbackend.ReadResult(qlResultDir, number)
	if err != nil {
		return qlbackend.Result{}, false, fmt.Errorf("PRINTER_ERROR: 印刷結果を読めません: %s", err)
	}
	return res, ok, nil
}
