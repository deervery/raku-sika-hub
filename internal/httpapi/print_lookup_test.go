package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/deervery/raku-sika-hub/internal/printer"
	"github.com/deervery/raku-sika-hub/internal/printer/qlbackend"
)

const lookupID = "1234567890abcdef1234567890abcdef"

func TestOneReservationUnderConcurrency(t *testing.T) {
	var l printLookups
	var wins atomic.Int32
	var wg sync.WaitGroup
	for range 30 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			switch l.reserve(lookupID, 1, time.Now()) {
			case 0:
				wins.Add(1)
			case http.StatusConflict:
			default:
				t.Error("unexpected response")
			}
		}()
	}
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatal(wins.Load())
	}
}

func TestPrintLookupAfterNavigation(t *testing.T) {
	now := time.Now()
	h := &Handler{}
	mux := http.NewServeMux()
	mux.HandleFunc("/printer/requests/{receipt}/result", h.HandlePrintLookup)
	check := func(method, id string, wantCode int, state string) {
		t.Helper()
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(method, "/printer/requests/"+id+"/result", nil))
		if rec.Code != wantCode || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatal(rec)
		}
		if state == "" {
			return
		}
		var r printLookup
		if err := json.Unmarshal(rec.Body.Bytes(), &r); err != nil || r.ID != id || r.State != state || r.Copies != 2 || strings.Contains(rec.Body.String(), "PRIVATE") {
			t.Fatal(rec.Body.String())
		}
	}
	check("GET", lookupID, 404, "")
	check("POST", lookupID, 405, "")
	h.lookups.reserve(lookupID, 2, now)
	check("GET", lookupID, 200, "processing")
	v := qlbackend.Result{JobID: "1", Pages: 2, Completed: 1, Outcome: qlbackend.OutcomeUnconfirmed, FinishedAt: now, SilentAfterSend: true, Message: "PRIVATE"}
	h.lookups.finish(lookupID, printer.PrintResult{QLStart: now, Expected: 2, JobID: "PRIVATE-1", Verdict: &v}, now)
	check("GET", lookupID, 200, "silent")
	check("GET", lookupID, 200, "silent")
	if h.lookups.reserve(lookupID, 2, now) != 409 {
		t.Fatal("replay allowed")
	}
	if _, ok := h.lookups.lookup(lookupID, now.Add(lookupLifetime), nil); ok {
		t.Fatal("expired record")
	}
}

func TestLookupVerifiesLateVerdict(t *testing.T) {
	now := time.Now()
	for name, change := range map[string]func(*qlbackend.Result){
		"ok":      func(*qlbackend.Result) {},
		"stale":   func(v *qlbackend.Result) { v.FinishedAt = now.Add(-time.Minute) },
		"future":  func(v *qlbackend.Result) { v.FinishedAt = now.Add(time.Minute) },
		"job":     func(v *qlbackend.Result) { v.JobID = "8" },
		"pages":   func(v *qlbackend.Result) { v.Pages = 3 },
		"partial": func(v *qlbackend.Result) { v.Completed = 1 },
	} {
		t.Run(name, func(t *testing.T) {
			var l printLookups
			l.reserve(lookupID, 2, now)
			l.finish(lookupID, printer.PrintResult{State: "pending", JobID: "test-7", Expected: 2, QLStart: now}, now)
			v := qlbackend.Result{JobID: "7", Pages: 2, Completed: 2, Outcome: qlbackend.OutcomePrinted, FinishedAt: now}
			change(&v)
			r, ok := l.lookup(lookupID, now, func(id string) (qlbackend.Result, bool, error) {
				if id != "test-7" {
					t.Fatal(id)
				}
				return v, true, nil
			})
			if !ok || (r.State == "printed") != (name == "ok") {
				t.Fatal(r)
			}
			if name == "ok" {
				cached, _ := l.lookup(lookupID, now, nil)
				if cached.Completed != 2 {
					t.Fatal(cached)
				}
			}
		})
	}
}
func TestQueueExitIsNotPrinterConfirmation(t *testing.T) {
	var l printLookups
	now := time.Now()
	l.reserve(lookupID, 1, now)
	l.finish(lookupID, printer.PrintResult{State: "done", JobID: "other-1"}, now)
	r, _ := l.lookup(lookupID, now, nil)
	if r.State != "unconfirmed" {
		t.Fatal(r)
	}
}
