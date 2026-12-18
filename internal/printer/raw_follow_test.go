package printer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/deervery/raku-sika-hub/internal/logging"
	"github.com/deervery/raku-sika-hub/internal/printer/qlbackend"
)

func readLogs(t *testing.T, dir string) string {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(dir, "*.log"))
	var b strings.Builder
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(data)
	}
	return b.String()
}

func useResultDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	qlResultDir = dir
	t.Cleanup(func() { qlResultDir = qlbackend.ResultDir })
	return dir
}

// A 30-label job answered "pending" at 60 s still gets its verdict into
// hub's log once rakuql writes it (siknue, 2026-12-17, jobs 3663–3667).
func TestFollowPendingResult_LogsTheLateVerdict(t *testing.T) {
	cases := []struct {
		name     string
		result   qlbackend.Result
		wantLine string
		wantWarn bool
	}{
		{"printed", qlbackend.Result{Outcome: qlbackend.OutcomePrinted, Pages: 30, Completed: 30, Message: "印刷しました。"},
			"printer result: job=Q-3663 outcome=printed completed=30/30 message=印刷しました。 reported=after-reply", false},
		{"roll ran out", qlbackend.Result{Outcome: qlbackend.OutcomeFailed, Pages: 30, Completed: 20, Message: "用紙がなくなりました。", Reasons: []string{"media-empty-error"}},
			"printer result: job=Q-3663 outcome=failed completed=20/30", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			results := useResultDir(t)
			oldPoll := pendingFollowPoll
			pendingFollowPoll = 10 * time.Millisecond
			defer func() { pendingFollowPoll = oldPoll }()

			logDir := t.TempDir()
			logger, err := logging.New(logDir, logging.LevelInfo)
			if err != nil {
				t.Fatal(err)
			}
			b := &Brother{logger: logger}

			done := make(chan struct{})
			go func() {
				b.followPendingResult("Q-3663", 5*time.Second)
				close(done)
			}()
			// The verdict arrives after hub answered.
			time.Sleep(50 * time.Millisecond)
			r := tc.result
			r.JobID = "3663"
			if err := qlbackend.WriteResult(results, r); err != nil {
				t.Fatal(err)
			}
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("followPendingResult did not return after the result was written")
			}

			logs := readLogs(t, logDir)
			if !strings.Contains(logs, tc.wantLine) {
				t.Fatalf("log lacks %q:\n%s", tc.wantLine, logs)
			}
			if got := strings.Contains(logs, "print failed after reply: job=Q-3663"); got != tc.wantWarn {
				t.Fatalf("print failed warning = %t, want %t:\n%s", got, tc.wantWarn, logs)
			}
			if tc.wantWarn && !strings.Contains(logs, "reasons=media-empty-error") {
				t.Fatalf("warning lacks the reason:\n%s", logs)
			}
		})
	}
}

func TestFollowPendingResult_GivesUpAtTheLimit(t *testing.T) {
	useResultDir(t)
	oldPoll := pendingFollowPoll
	pendingFollowPoll = 10 * time.Millisecond
	defer func() { pendingFollowPoll = oldPoll }()

	logDir := t.TempDir()
	logger, err := logging.New(logDir, logging.LevelInfo)
	if err != nil {
		t.Fatal(err)
	}
	b := &Brother{logger: logger}
	b.followPendingResult("Q-9", 50*time.Millisecond)
	if logs := readLogs(t, logDir); !strings.Contains(logs, "no printer result for job Q-9 within") {
		t.Fatalf("missing give-up line:\n%s", logs)
	}
}

// The limit must outlast a job whose every label hits the per-label timeout.
func TestPendingFollowLimit_OutlastsTheBackend(t *testing.T) {
	s := qlbackend.NewSender(nil)
	for _, copies := range []int{1, 30, 100} {
		worst := 2*s.PreflightTimeout + s.WriteTimeout + time.Duration(copies)*s.PerPageTimeout
		if got := pendingFollowLimit(copies); got <= worst {
			t.Errorf("%d copies: limit %v, backend may take %v", copies, got, worst)
		}
	}
}

func TestJobResult(t *testing.T) {
	results := useResultDir(t)
	b := &Brother{}

	if _, ok, err := b.JobResult("Brother_QL_820NWB_raw-3663"); ok || err != nil {
		t.Fatalf("before the verdict: ok=%t err=%v", ok, err)
	}
	if err := qlbackend.WriteResult(results, qlbackend.Result{JobID: "3663", Outcome: qlbackend.OutcomePrinted, Pages: 30, Completed: 30}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"Brother_QL_820NWB_raw-3663", "3663"} {
		res, ok, err := b.JobResult(id)
		if err != nil || !ok || res.Outcome != qlbackend.OutcomePrinted || res.Completed != 30 {
			t.Fatalf("%s: res=%+v ok=%t err=%v", id, res, ok, err)
		}
	}
	// A crafted id never reaches the file system as a path.
	if _, _, err := b.JobResult("Q-../../etc/passwd"); err == nil {
		t.Fatal("expected an error for a non-numeric job id")
	}
}
