package hostd

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type readyTransport struct {
	base                    http.RoundTripper
	f                       *updateFixture
	status, failures, reads int
	connection              bool
	times                   []time.Time
}

type interruptedBody struct{}

func (interruptedBody) Read(p []byte) (int, error) {
	return copy(p, `{"heartbeat":`), errors.New("connection interrupted")
}
func (interruptedBody) Close() error { return nil }

type oversizedInterruptedBody struct{ remaining int }

func (b *oversizedInterruptedBody) Read(p []byte) (int, error) {
	n := len(p)
	if n > b.remaining {
		n = b.remaining
	}
	for i := range p[:n] {
		p[i] = ' '
	}
	b.remaining -= n
	if b.remaining == 0 {
		return n, errors.New("connection interrupted")
	}
	return n, nil
}
func (b *oversizedInterruptedBody) Close() error { return nil }

type readyResponseTransport struct {
	base   http.RoundTripper
	f      *updateFixture
	mode   string
	reads  int
	cancel context.CancelFunc
}

func (rt *readyResponseTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.HasSuffix(req.URL.Path, "desired-image") && rt.f.Starts > 0 {
		rt.reads++
		if rt.reads == 1 && rt.mode != "block" {
			var body io.ReadCloser = interruptedBody{}
			if rt.mode == "invalid" {
				body = io.NopCloser(strings.NewReader("{"))
			}
			if rt.mode == "oversize" {
				body = io.NopCloser(strings.NewReader(strings.Repeat(" ", 2<<20+1)))
			}
			if rt.mode == "oversize_read_error" {
				body = &oversizedInterruptedBody{remaining: 2<<20 + 1}
			}
			return &http.Response{StatusCode: 200, Body: body, Header: make(http.Header), Request: req}, nil
		}
		if rt.mode == "block" {
			if rt.reads == 1 {
				return &http.Response{StatusCode: 503, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header), Request: req}, nil
			}
			if rt.cancel != nil {
				rt.cancel()
			}
			<-req.Context().Done()
			return nil, req.Context().Err()
		}
	}
	return rt.base.RoundTrip(req)
}

func TestReadyBlockedSnapshotCallerCancellation(t *testing.T) {
	f := newUpdateFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rt := &readyResponseTransport{base: f.Runtime.HTTP.Transport, f: f, mode: "block", cancel: cancel}
	f.Runtime.HTTP.Transport = rt
	_, err := f.Runtime.ImmediateUpdate(ctx, f.Now.Add(time.Minute))
	var state *UpdateState
	loadErr := f.Runtime.load("state.json", &state)
	if !errors.Is(err, context.Canceled) || loadErr != nil || rt.reads != 2 || f.Restores != 0 || len(f.Reported) != 0 || state == nil || state.Phase != "readying" {
		t.Fatalf("err=%v load=%v reads=%d restores=%d reports=%v state=%+v", err, loadErr, rt.reads, f.Restores, f.Reported, state)
	}
}

func TestReadyBodyReadAndInvalidResponses(t *testing.T) {
	for _, tc := range []struct {
		mode, reason, report string
		reads, restores      int
	}{
		{"read_error", "success", "success", 2, 0},
		{"invalid", "ready_failed", "failed", 1, 1},
		{"oversize", "ready_failed", "failed", 1, 1},
		{"oversize_read_error", "ready_failed", "failed", 1, 1},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			f := newUpdateFixture(t)
			rt := &readyResponseTransport{base: f.Runtime.HTTP.Transport, f: f, mode: tc.mode}
			f.Runtime.HTTP.Transport = rt
			start := f.Now
			got, err := f.Runtime.ImmediateUpdate(context.Background(), f.Now.Add(time.Minute))
			if err != nil || got.Reason != tc.reason || f.Restores != tc.restores || rt.reads != tc.reads || len(f.Reported) != 1 || f.Reported[0] != tc.report || (tc.reads == 2 && f.Now.Sub(start) < 5*time.Second) {
				t.Fatalf("result=%+v err=%v restores=%d reads=%d reports=%v elapsed=%v", got, err, f.Restores, rt.reads, f.Reported, f.Now.Sub(start))
			}
		})
	}
}

func TestReadyBlockedSnapshotHonorsDeadlines(t *testing.T) {
	for _, mode := range []string{"ready_deadline", "limit"} {
		t.Run(mode, func(t *testing.T) {
			f := newUpdateFixture(t)
			f.Runtime.Config.ReadySeconds = 6
			limit := f.Now.Add(time.Minute)
			if mode == "limit" {
				f.Runtime.Config.ReadySeconds = 60
				limit = f.Now.Add(12 * time.Second)
			}
			rt := &readyResponseTransport{base: f.Runtime.HTTP.Transport, f: f, mode: "block"}
			f.Runtime.HTTP.Transport = rt
			got, err := f.Runtime.ImmediateUpdate(context.Background(), limit)
			var state *UpdateState
			loadErr := f.Runtime.load("state.json", &state)
			if err != nil || loadErr != nil || rt.reads != 2 {
				t.Fatalf("result=%+v err=%v load=%v reads=%d", got, err, loadErr, rt.reads)
			}
			if mode == "ready_deadline" && (got.Reason != "ready_failed" || f.Restores != 1 || len(f.Reported) != 1 || f.Reported[0] != "failed") {
				t.Fatalf("result=%+v restores=%d reports=%v", got, f.Restores, f.Reported)
			}
			if mode == "limit" && (got.Reason != "wait_timeout" || f.Restores != 0 || len(f.Reported) != 0 || state == nil || state.Phase != "readying") {
				t.Fatalf("result=%+v restores=%d reports=%v state=%+v", got, f.Restores, f.Reported, state)
			}
		})
	}
}

func (rt *readyTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.HasSuffix(req.URL.Path, "desired-image") && rt.f.Starts > 0 {
		rt.reads++
		rt.times = append(rt.times, rt.f.Now)
		if rt.failures != 0 {
			if rt.failures > 0 {
				rt.failures--
			}
			if rt.connection {
				return nil, errors.New("connection failed")
			}
			return &http.Response{StatusCode: rt.status, Body: io.NopCloser(strings.NewReader("")), Header: make(http.Header), Request: req}, nil
		}
	}
	return rt.base.RoundTrip(req)
}
func retryTransport(f *updateFixture, status, failures int) *readyTransport {
	rt := &readyTransport{base: f.Runtime.HTTP.Transport, f: f, status: status, failures: failures}
	f.Runtime.HTTP.Transport = rt
	return rt
}
func TestNormalUpdateRetriesReadySnapshot(t *testing.T) {
	f := newUpdateFixture(t)
	rt := retryTransport(f, 503, 1)
	if err := f.Runtime.updateCycle(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.Now = f.Now.Add(time.Minute)
	if err := f.Runtime.updateCycle(context.Background()); err != nil || f.Starts != 1 || f.Restores != 0 || len(f.Reported) != 1 || f.Reported[0] != "success" || rt.reads != 2 {
		t.Fatalf("err=%v starts=%d restores=%d reports=%v reads=%d", err, f.Starts, f.Restores, f.Reported, rt.reads)
	}
}
func TestImmediateAndInstallRetryReadySnapshot(t *testing.T) {
	t.Run("immediate", func(t *testing.T) {
		f := newUpdateFixture(t)
		rt := retryTransport(f, 503, 1)
		got, err := f.Runtime.ImmediateUpdate(context.Background(), f.Now.Add(time.Minute))
		if err != nil || got.Reason != "success" || f.Starts != 1 || f.Restores != 0 || rt.reads != 2 {
			t.Fatalf("result=%+v err=%v starts=%d restores=%d reads=%d", got, err, f.Starts, f.Restores, rt.reads)
		}
	})
	t.Run("install", func(t *testing.T) {
		f := newInstallFixture(t)
		rt := retryTransport(f.updateFixture, 503, 1)
		installCycles(t, f)
		requireCommandReason(t, f, "done")
		if f.Starts != 1 || f.Restores != 0 || rt.reads != 2 {
			t.Fatalf("starts=%d restores=%d reads=%d", f.Starts, f.Restores, rt.reads)
		}
	})
}
func TestReadySnapshotRetryDeadline(t *testing.T) {
	t.Run("immediate", func(t *testing.T) {
		f := newUpdateFixture(t)
		rt := retryTransport(f, 503, -1)
		got, err := f.Runtime.ImmediateUpdate(context.Background(), f.Now.Add(time.Minute))
		if err != nil || got.Reason != "ready_failed" || f.Restores != 1 || len(f.Reported) != 1 || f.Reported[0] != "failed" || rt.reads != 2 || !f.Now.Equal(rt.times[0].Add(10*time.Second)) {
			t.Fatalf("result=%+v err=%v restores=%d reports=%v times=%v", got, err, f.Restores, f.Reported, rt.times)
		}
	})
	t.Run("normal", func(t *testing.T) {
		f := newUpdateFixture(t)
		rt := retryTransport(f, 503, -1)
		if err := f.Runtime.updateCycle(context.Background()); err != nil {
			t.Fatal(err)
		}
		f.Now = f.Now.Add(time.Minute)
		if err := f.Runtime.updateCycle(context.Background()); err != nil || f.Restores != 1 || len(f.Reported) != 1 || f.Reported[0] != "failed" || rt.reads != 2 || !f.Now.Equal(rt.times[0].Add(10*time.Second)) {
			t.Fatalf("err=%v restores=%d reports=%v times=%v", err, f.Restores, f.Reported, rt.times)
		}
	})
	t.Run("install", func(t *testing.T) {
		f := newInstallFixture(t)
		rt := retryTransport(f.updateFixture, 503, -1)
		installCycles(t, f)
		requireCommandReason(t, f, "verify_failed")
		if f.Restores != 1 || rt.reads != 2 || !f.Now.Equal(rt.times[0].Add(10*time.Second)) {
			t.Fatalf("restores=%d times=%v", f.Restores, rt.times)
		}
	})
	t.Run("limit", func(t *testing.T) {
		f := newUpdateFixture(t)
		f.Runtime.Config.ReadySeconds = 60
		rt := retryTransport(f, 503, -1)
		got, err := f.Runtime.ImmediateUpdate(context.Background(), f.Now.Add(12*time.Second))
		var state *UpdateState
		loadErr := f.Runtime.load("state.json", &state)
		if err != nil || got.Reason != "wait_timeout" || f.Restores != 0 || state == nil || state.Phase != "readying" || loadErr != nil || rt.reads == 0 {
			t.Fatalf("result=%+v err=%v state=%+v load=%v reads=%d", got, err, state, loadErr, rt.reads)
		}
	})
}
func TestReadySnapshotRetryClassification(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		connection bool
		want       string
		reads      int
	}{{"connection", 0, true, "ready", 2}, {"429", 429, false, "ready", 2}, {"401", 401, false, "ready_failed", 1}, {"403", 403, false, "ready_failed", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUpdateFixture(t)
			f.Starts = 1
			rt := retryTransport(f, tc.status, 1)
			rt.connection = tc.connection
			s := &UpdateState{Target: f.Target, UpdateStarted: f.Now.Add(-time.Second)}
			start := f.Now
			got, err := f.Runtime.waitReadyUntil(context.Background(), s, time.Time{}, false, nil)
			if err != nil || got != tc.want || rt.reads != tc.reads || (tc.reads == 2 && f.Now.Sub(start) != 5*time.Second) {
				t.Fatalf("got=%s err=%v reads=%d elapsed=%v", got, err, rt.reads, f.Now.Sub(start))
			}
		})
	}
	t.Run("cancel", func(t *testing.T) {
		f := newUpdateFixture(t)
		f.Starts = 1
		rt := retryTransport(f, 503, -1)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		f.Runtime.Sleep = func(context.Context, time.Duration) error { cancel(); return ctx.Err() }
		got, err := f.Runtime.waitReadyUntil(ctx, &UpdateState{Target: f.Target}, time.Time{}, false, nil)
		if err != nil || got != "cancelled" || rt.reads != 1 {
			t.Fatalf("got=%s err=%v reads=%d", got, err, rt.reads)
		}
	})
	t.Run("expired resume", func(t *testing.T) {
		f := newUpdateFixture(t)
		f.Starts = 1
		rt := retryTransport(f, 503, -1)
		s := &UpdateState{Target: f.Target, ReadyDeadline: f.Now.Add(-time.Second)}
		got, err := f.Runtime.waitReadyUntil(context.Background(), s, time.Time{}, true, nil)
		if err != nil || got != "ready_failed" || rt.reads != 1 {
			t.Fatalf("got=%s err=%v reads=%d", got, err, rt.reads)
		}
	})
}
