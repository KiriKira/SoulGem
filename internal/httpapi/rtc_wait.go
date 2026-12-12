package httpapi

import (
	"context"
	"net/http"
	"strconv"
	"sync"
	"time"
)

// A long-polled RTC read waits at most this long. The client's read timeout
// (20s) and the server's write timeout (30s) both stay well clear of it, and a
// carrier NAT keeps an idle TCP flow far longer than this.
const rtcWaitMax = 5 * time.Second

// Waiters re-check the database at this interval even without a local wake-up.
// Every commit in this process wakes its waiters at once, so the re-check only
// bounds how late a change committed elsewhere (another API replica, a manual
// fix) is seen; each one is a single indexed query that decodes the checkpoint
// only when it changed. Clients stop long-polling once a call is connected.
const rtcWaitRecheck = time.Second

// rtcWaiters wakes long-polled reads in this process when a leg or a call's
// media choice changes. It carries no data: a woken reader always re-reads.
type rtcWaiters struct {
	mu   sync.Mutex
	keys map[string]*rtcWaitKey
}

type rtcWaitKey struct {
	changed chan struct{}
	refs    int
}

func newRTCWaiters() *rtcWaiters { return &rtcWaiters{keys: map[string]*rtcWaitKey{}} }

// watch returns a channel closed by the next notify for key. Call release when
// done waiting on it.
func (w *rtcWaiters) watch(key string) (<-chan struct{}, func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	k := w.keys[key]
	if k == nil {
		k = &rtcWaitKey{changed: make(chan struct{})}
		w.keys[key] = k
	}
	k.refs++
	return k.changed, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		k.refs--
		if k.refs == 0 && w.keys[key] == k {
			delete(w.keys, key)
		}
	}
}

func (w *rtcWaiters) notify(key string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if k := w.keys[key]; k != nil {
		close(k.changed)
		delete(w.keys, key)
	}
}

func (w *rtcWaiters) size() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.keys)
}

func rtcLegKey(legID string) string    { return "leg:" + legID }
func rtcMediaKey(callID string) string { return "media:" + callID }

func (s *Server) rtcNotify(key string) {
	if s.rtc != nil && s.rtc.waits != nil {
		s.rtc.waits.notify(key)
	}
}

// rtcWaitParam parses the optional wait_ms query parameter. Absent means do
// not wait. Larger values are accepted and capped, so a client never needs to
// know this server's limit.
func rtcWaitParam(r *http.Request) (time.Duration, bool) {
	raw := r.URL.Query().Get("wait_ms")
	if raw == "" {
		return 0, true
	}
	ms, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || ms < 0 || ms > 60000 {
		return 0, false
	}
	return min(time.Duration(ms)*time.Millisecond, rtcWaitMax), true
}

// rtcWait calls ready until it reports true, wait has passed or the client
// goes away. It wakes on a local notify for key and re-checks on its own
// every rtcWaitRecheck. ready runs at least once. An error means the request
// ended and nothing should be written.
func (s *Server) rtcWait(ctx context.Context, key string, wait time.Duration, ready func() bool) error {
	var deadline <-chan time.Time
	if wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		deadline = timer.C
	}
	for {
		// Watch before checking, so a change committed in between still wakes us.
		changed, release := s.rtc.waits.watch(key)
		if ready() || wait <= 0 {
			release()
			return nil
		}
		recheck := time.NewTimer(rtcWaitRecheck)
		select {
		case <-changed:
		case <-recheck.C:
		case <-deadline:
			recheck.Stop()
			release()
			return nil
		case <-ctx.Done():
			recheck.Stop()
			release()
			return ctx.Err()
		}
		recheck.Stop()
		release()
	}
}

// rtcLegWaitParams parses a leg read's long-poll parameters. It waits only
// with both wait_ms and after; active=0|1 also ends the wait when the gateway's
// cellular_active flag differs from what the reader has seen.
func rtcLegWaitParams(r *http.Request) (wait time.Duration, after int64, active *bool, ok bool) {
	wait, ok = rtcWaitParam(r)
	if !ok {
		return 0, 0, nil, false
	}
	q := r.URL.Query()
	if raw := q.Get("after"); raw != "" {
		var err error
		if after, err = strconv.ParseInt(raw, 10, 64); err != nil || after < 0 {
			return 0, 0, nil, false
		}
	} else {
		wait = 0
	}
	switch q.Get("active") {
	case "":
	case "0":
		active = new(bool)
	case "1":
		active = new(bool)
		*active = true
	default:
		return 0, 0, nil, false
	}
	return wait, after, active, true
}
