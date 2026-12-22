package httpapi

import (
	"net/http"
	"regexp"
	"sync"
	"time"

	"github.com/deervery/raku-sika-hub/internal/printer"
	"github.com/deervery/raku-sika-hub/internal/printer/qlbackend"
)

// This lookup covers a page navigation during a normal synchronous POST.
// It is intentionally not a spooler: no label data, no retry, no claim of
// idempotency across Hub restarts. Missing records always mean unknown.
const lookupLifetime = time.Hour
const maxLookups = 2048

var validLookup = regexp.MustCompile(`^[a-f0-9]{32}$`)

type printLookup struct {
	ID         string `json:"receiptId"`
	State      string `json:"state"`
	Copies     int    `json:"copies"`
	Completed  int    `json:"completed"`
	expires    time.Time
	submission printer.PrintResult // only job id, expected count, submission time
}

type printLookups struct {
	mu      sync.Mutex
	records map[string]printLookup
}

func (l *printLookups) reserve(id string, copies int, now time.Time) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.records == nil {
		l.records = make(map[string]printLookup)
	}
	for k, r := range l.records {
		if r.State != "processing" && !now.Before(r.expires) {
			delete(l.records, k)
		}
	}
	if _, exists := l.records[id]; exists {
		return http.StatusConflict
	}
	if len(l.records) >= maxLookups {
		return http.StatusServiceUnavailable
	}
	l.records[id] = printLookup{ID: id, Copies: copies, State: "processing", expires: now.Add(lookupLifetime)}
	return 0
}

func (r *printLookup) apply(v qlbackend.Result, now time.Time) {
	if !r.submission.MatchesVerdict(v, now) || r.Copies != v.Pages {
		return
	}
	switch v.Outcome {
	case qlbackend.OutcomePrinted:
		r.State = "printed"
	case qlbackend.OutcomeFailed, qlbackend.OutcomeCanceled:
		r.State = "failed"
	case qlbackend.OutcomeUnconfirmed:
		r.State = "unconfirmed"
		if v.SilentAfterSend {
			r.State = "silent"
		}
	default:
		return
	}
	r.Completed = v.Completed
	r.submission = printer.PrintResult{}
}

func (l *printLookups) finish(id string, result printer.PrintResult, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, ok := l.records[id]
	if !ok || r.State != "processing" {
		return
	}
	r.State = "unconfirmed"
	if !result.QLStart.IsZero() && result.JobID != "" {
		r.submission = printer.PrintResult{QLStart: result.QLStart, Expected: result.Expected, JobID: result.JobID}
		if result.State == "pending" && result.Diagnosis == nil {
			r.State = "pending"
		}
		if result.Verdict != nil {
			r.apply(*result.Verdict, now)
		}
	}
	l.records[id] = r
}

func (l *printLookups) lookup(id string, now time.Time, read func(string) (qlbackend.Result, bool, error)) (printLookup, bool) {
	l.mu.Lock()
	r, ok := l.records[id]
	l.mu.Unlock()
	if !ok || !now.Before(r.expires) {
		return printLookup{}, false
	}
	if r.submission.JobID != "" {
		v, found, err := read(r.submission.JobID)
		if err != nil {
			r.State = "unconfirmed"
		} else if found {
			r.State = "unconfirmed"
			r.apply(v, now)
			if r.submission.JobID == "" {
				l.mu.Lock()
				if l.records[id].expires == r.expires {
					l.records[id] = r
				}
				l.mu.Unlock()
			}
		}
	}
	return r, true
}

func (h *Handler) HandlePrintLookup(w http.ResponseWriter, req *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if req.Method != http.MethodGet {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	id := req.PathValue("receipt")
	if validLookup.MatchString(id) {
		if entry, ok := h.lookups.lookup(id, time.Now(), h.printer.JobResult); ok {
			writeJSON(w, http.StatusOK, entry)
			return
		}
	}
	writeError(w, http.StatusNotFound, "UNKNOWN_PRINT", "印刷結果を確認できません。排紙と印刷キューを確認してください。")
}
