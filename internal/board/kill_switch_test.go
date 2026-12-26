package board

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dnexdev/openintern/internal/model"
)

// A file that is not exactly a kill switch is an error, never an empty one,
// and the error does not repeat what the file holds.
func TestParseKillSwitchRefusesMalformedFiles(t *testing.T) {
	const id = "aaaaaaaa-0000-4000-8000-000000000001"
	for name, input := range map[string]string{
		"empty file":            ``,
		"only spaces":           " \n",
		"null":                  `null`,
		"a list":                `["` + id + `"]`,
		"a string":              `"` + id + `"`,
		"a number":              `1`,
		"misspelt key":          `{"job":["` + id + `"]}`,
		"capital key":           `{"Jobs":["` + id + `"]}`,
		"unknown key":           `{"jobs":["` + id + `"],"note":"` + id + `"}`,
		"the id as a key":       `{"` + id + `":true}`,
		"repeated key":          `{"jobs":["` + id + `"],"jobs":[]}`,
		"null list":             `{"jobs":null}`,
		"null in a list":        `{"jobs":["` + id + `",null]}`,
		"number in a list":      `{"companies":["` + id + `",1]}`,
		"string for a list":     `{"hosts":"` + id + `"}`,
		"object for a list":     `{"jobs":{"` + id + `":true}}`,
		"maintenance as text":   `{"maintenance":"yes"}`,
		"maintenance null":      `{"maintenance":null}`,
		"message as a number":   `{"message":1}`,
		"message null":          `{"message":null}`,
		"trailing comma":        `{"jobs":["` + id + `"],}`,
		"unclosed":              `{"jobs":["` + id + `"]`,
		"text after the object": `{"jobs":["` + id + `"]} x`,
		"two objects":           `{"jobs":["` + id + `"]}{}`,
		"a web page":            `<!doctype html><title>` + id + `</title>`,
	} {
		ks, err := ParseKillSwitch([]byte(input))
		if err == nil {
			t.Errorf("%s: read as a kill switch hiding %d jobs", name, len(ks.Jobs))
			continue
		}
		if strings.Contains(err.Error(), id) || strings.Contains(err.Error(), "aaaa") {
			t.Errorf("%s: the error quotes the file: %v", name, err)
		}
	}

	for name, input := range map[string]string{
		"empty object": `{}`,
		"empty lists":  `{"jobs":[],"companies":[],"hosts":[],"maintenance":false,"message":""}`,
		"spaced":       "\n {\n \"jobs\" : [ ]\n }\n",
	} {
		ks, err := ParseKillSwitch([]byte(input))
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if ks.Jobs == nil || len(ks.Jobs)+len(ks.Companies)+len(ks.Hosts) != 0 || ks.Maintenance || ks.Message != nil {
			t.Errorf("%s: not an empty kill switch: %+v", name, ks)
		}
	}
}

// docs/killswitch.example.json is the file the runbook says to start from:
// it must load and must hide nothing.
func TestKillSwitchExampleFileLoads(t *testing.T) {
	body, err := os.ReadFile("../../docs/killswitch.example.json")
	if err != nil {
		t.Fatal(err)
	}
	ks, err := ParseKillSwitch(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(ks.Jobs)+len(ks.Companies)+len(ks.Hosts) != 0 || ks.Maintenance || ks.Message != nil {
		t.Fatalf("the example hides something or turns maintenance on: %+v", ks)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(body, &keys); err != nil {
		t.Fatal(err)
	}
	for _, key := range strings.Split(killSwitchKeys, ", ") {
		if _, ok := keys[key]; !ok {
			t.Errorf("the example does not show the key %q", key)
		}
	}
}

// killWorld is a dump that always loads and a kill switch source whose
// answer, speed and availability the test controls.
type killWorld struct {
	mu     sync.Mutex
	dump   []byte
	kill   string
	status int
	hang   bool          // never answer: wait for the request to be given up
	fail   error         // when set, the request fails with it
	hold   chan struct{} // when set, answer only once it is closed
	reads  atomic.Int32  // requests for the kill switch
	ms     atomic.Int64
}

const killTestURL = "http://ops.invalid/secret-token/kill.json"

func (w *killWorld) RoundTrip(r *http.Request) (*http.Response, error) {
	// Like the real transport, give up on a request that is already over.
	if err := r.Context().Err(); err != nil {
		return nil, err
	}
	answer := func(status int, body []byte) (*http.Response, error) {
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(bytes.NewReader(body)), Request: r}, nil
	}
	switch path.Base(r.URL.Path) {
	case "jobs.json":
		return answer(http.StatusOK, w.dump)
	case "kill.json":
	default:
		return answer(http.StatusNotFound, nil)
	}
	w.reads.Add(1)
	w.mu.Lock()
	body, status, hang, hold, fail := w.kill, w.status, w.hang, w.hold, w.fail
	w.mu.Unlock()
	if fail != nil {
		return nil, fail
	}
	if hang {
		<-r.Context().Done()
		return nil, r.Context().Err()
	}
	if hold != nil {
		<-hold
	}
	return answer(status, []byte(body))
}

func (w *killWorld) set(status int, kill string) {
	w.mu.Lock()
	w.status, w.kill = status, kill
	w.mu.Unlock()
}

func (w *killWorld) now() time.Time          { return time.UnixMilli(w.ms.Load()).UTC() }
func (w *killWorld) advance(d time.Duration) { w.ms.Add(d.Milliseconds()) }

var (
	killTarget = liveTestJob("aaaaaaaa-0000-4000-8000-000000000001", "target", "https://target.example/apply", liveBase)
	killOther  = liveTestJob("bbbbbbbb-0000-4000-8000-000000000002", "other", "https://other.example/apply", liveBase)
)

const hideTarget = `{"jobs":["aaaaaaaa-0000-4000-8000-000000000001"]}`

// newKillWorld is a store with a kill switch source and the real refresh
// window, over a dump holding killTarget and killOther.
func newKillWorld(t *testing.T, status int, kill string) (*killWorld, *Store) {
	t.Helper()
	t.Setenv("OPENINTERN_APPLY_HOSTS", "off")
	world := &killWorld{status: status, kill: kill}
	world.dump, _ = json.Marshal(model.JobsDump{GeneratedAt: stamp(liveBase), Count: 2, Jobs: []model.DumpJob{killTarget, killOther}})
	world.ms.Store(liveBase.UnixMilli())
	store := NewStore(Options{
		DumpSource:       "http://state.invalid/jobs.json",
		KillSwitchSource: killTestURL,
		HTTPClient:       &http.Client{Transport: world},
		Now:              world.now,
	})
	return world, store
}

// captureLog collects what the store logs during the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	var mu sync.Mutex
	log.SetOutput(writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return buf.Write(p)
	}))
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return &buf
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// shows lists the ways of reaching listings that show any job at all.
func shows(store *Store) []string {
	var open []string
	for name, check := range seenBy(store, killTarget) {
		if check() {
			open = append(open, "target by "+name)
		}
	}
	for name, check := range seenBy(store, killOther) {
		if name != "status" && name != "stats" && check() {
			open = append(open, "other by "+name)
		}
	}
	return open
}

func targetHidden(t *testing.T, store *Store, when string) {
	t.Helper()
	for name, check := range seenBy(store, killTarget) {
		if name != "status" && name != "stats" && check() {
			t.Fatalf("%s: the hidden job is shown by %s", when, name)
		}
	}
	if detail, _, err := store.Job(context.Background(), killOther.ID); err != nil || detail == nil {
		t.Fatalf("%s: the other job is not shown (%v)", when, err)
	}
}

// With a kill switch configured and never read, no listing is shown by any
// route, the reason is logged without the source or the file, the source is
// asked again after the short retry interval and not before, and the first
// good read puts the list in force.
func TestKillSwitchNeverLoadedWithholdsListings(t *testing.T) {
	for name, failure := range map[string]func(*killWorld){
		"server error":   func(w *killWorld) { w.set(http.StatusInternalServerError, hideTarget) },
		"not found":      func(w *killWorld) { w.set(http.StatusNotFound, "") },
		"a list":         func(w *killWorld) { w.set(http.StatusOK, `["aaaaaaaa-0000-4000-8000-000000000001"]`) },
		"misspelt key":   func(w *killWorld) { w.set(http.StatusOK, `{"job":["aaaaaaaa-0000-4000-8000-000000000001"]}`) },
		"empty file":     func(w *killWorld) { w.set(http.StatusOK, "") },
		"null":           func(w *killWorld) { w.set(http.StatusOK, "null") },
		"truncated file": func(w *killWorld) { w.set(http.StatusOK, `{"jobs":["aaaaaaaa-0000-4000-`) },
	} {
		t.Run(name, func(t *testing.T) {
			logged := captureLog(t)
			world, store := newKillWorld(t, http.StatusOK, hideTarget)
			failure(world)
			ctx := context.Background()

			if _, err := store.RefreshKillSwitch(ctx); !errors.Is(err, ErrKillSwitchUnavailable) {
				t.Fatalf("first read: err = %v, want ErrKillSwitchUnavailable", err)
			}
			if open := shows(store); len(open) > 0 {
				t.Fatalf("listings shown with no kill switch loaded: %v", open)
			}
			if _, err := store.Query(ctx, FamilyQuery{Limit: 10}); !errors.Is(err, ErrKillSwitchUnavailable) {
				t.Fatalf("Query err = %v, want ErrKillSwitchUnavailable", err)
			}
			if got := world.reads.Load(); got != 1 {
				t.Fatalf("%d reads of the source during the retry pause, want 1", got)
			}
			out := logged.String()
			if !strings.Contains(out, "kill switch: no list loaded") {
				t.Errorf("the failure was not logged: %q", out)
			}
			for _, secret := range []string{"secret-token", "ops.invalid", "aaaaaaaa", "target"} {
				if strings.Contains(out, secret) {
					t.Errorf("the log names %q: %q", secret, out)
				}
			}

			// Still failing a moment before the retry is due: no new read.
			world.advance(KillSwitchRetryInterval - time.Millisecond)
			if _, err := store.RefreshKillSwitch(ctx); !errors.Is(err, ErrKillSwitchUnavailable) || world.reads.Load() != 1 {
				t.Fatalf("before the retry: err = %v, reads = %d", err, world.reads.Load())
			}
			// Due, and the source is good again.
			world.set(http.StatusOK, hideTarget)
			world.advance(time.Millisecond)
			if _, err := store.RefreshKillSwitch(ctx); err != nil || world.reads.Load() != 2 {
				t.Fatalf("at the retry: err = %v, reads = %d", err, world.reads.Load())
			}
			targetHidden(t, store, "after the first good read")
		})
	}
}

// A network failure is logged by its kind. Its own text names the host.
func TestKillSwitchLogDoesNotNameTheHost(t *testing.T) {
	for want, fail := range map[string]error{
		"the host name was not found": &net.DNSError{Err: "no such host", Name: "ops.invalid", IsNotFound: true},
		"could not connect": &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(192, 0, 2, 7), Port: 443},
			Err: errors.New("connect to ops.invalid: connection refused")},
		"request failed": errors.New("tls: failed to verify certificate for ops.invalid"),
	} {
		logged := captureLog(t)
		world, store := newKillWorld(t, http.StatusOK, hideTarget)
		world.mu.Lock()
		world.fail = fail
		world.mu.Unlock()
		if _, err := store.RefreshKillSwitch(context.Background()); !errors.Is(err, ErrKillSwitchUnavailable) {
			t.Fatalf("%s: err = %v", want, err)
		}
		out := logged.String()
		if !strings.Contains(out, want) {
			t.Errorf("log %q does not say %q", out, want)
		}
		for _, secret := range []string{"ops.invalid", "secret-token", "192.0.2.7", "kill.json"} {
			if strings.Contains(out, secret) {
				t.Errorf("the log names %q: %q", secret, out)
			}
		}
	}
}

// A refresh that fails leaves the last good list in force for as long as it
// keeps failing, tries again after the short interval, and logs each failure.
func TestKillSwitchFailedRefreshKeepsLastGoodList(t *testing.T) {
	for name, failure := range map[string]func(*killWorld){
		"server error": func(w *killWorld) { w.set(http.StatusBadGateway, "") },
		"a list":       func(w *killWorld) { w.set(http.StatusOK, `["aaaaaaaa-0000-4000-8000-000000000001"]`) },
		"misspelt key": func(w *killWorld) { w.set(http.StatusOK, `{"job":["aaaaaaaa-0000-4000-8000-000000000001"]}`) },
		"null":         func(w *killWorld) { w.set(http.StatusOK, `null`) },
		"a string":     func(w *killWorld) { w.set(http.StatusOK, `"x"`) },
		"null list":    func(w *killWorld) { w.set(http.StatusOK, `{"jobs":null}`) },
		"empty file":   func(w *killWorld) { w.set(http.StatusOK, ``) },
	} {
		t.Run(name, func(t *testing.T) {
			logged := captureLog(t)
			world, store := newKillWorld(t, http.StatusOK, hideTarget)
			targetHidden(t, store, "with the good list")

			failure(world)
			world.advance(KillSwitchRefreshInterval)
			targetHidden(t, store, "after a failed refresh")
			if got := world.reads.Load(); got != 2 {
				t.Fatalf("%d reads, want 2 (one good, one failed)", got)
			}
			if !strings.Contains(logged.String(), "the last good list stays in force") {
				t.Errorf("the failed refresh was not logged: %q", logged.String())
			}

			// A day of failures, retried every interval, never lifts the hide.
			for range 5 {
				world.advance(KillSwitchRetryInterval)
				targetHidden(t, store, "while the refresh keeps failing")
			}
			world.advance(24 * time.Hour)
			targetHidden(t, store, "a day later")
			if got, want := world.reads.Load(), int32(8); got != want {
				t.Fatalf("%d reads, want %d: one per retry interval", got, want)
			}
			if got := strings.Count(logged.String(), "kill switch: not refreshed"); got != 7 {
				t.Errorf("%d failures logged, want 7: one per failed read", got)
			}

			// Fixed, and the edit (the hide lifted) arrives at the next retry,
			// not a whole refresh window later.
			world.set(http.StatusOK, `{}`)
			world.advance(KillSwitchRetryInterval)
			if detail, _, _ := store.Job(context.Background(), killTarget.ID); detail == nil {
				t.Fatal("the lifted hide did not arrive at the next retry")
			}
		})
	}
}

// A good list is not read again inside the refresh window.
func TestKillSwitchReadOncePerWindow(t *testing.T) {
	world, store := newKillWorld(t, http.StatusOK, hideTarget)
	targetHidden(t, store, "at the start")
	world.advance(KillSwitchRefreshInterval - time.Millisecond)
	targetHidden(t, store, "inside the window")
	if got := world.reads.Load(); got != 1 {
		t.Fatalf("%d reads inside one window, want 1", got)
	}
	world.set(http.StatusOK, `{}`)
	world.advance(time.Millisecond)
	if detail, _, _ := store.Job(context.Background(), killTarget.ID); detail == nil || world.reads.Load() != 2 {
		t.Fatalf("the window ended and the edit was not read (reads = %d)", world.reads.Load())
	}
}

// The first request of an instance is cancelled before the kill switch is
// read. The read still happens, and what it finds holds for the next request.
func TestKillSwitchSurvivesCancelledFirstRequest(t *testing.T) {
	world, store := newKillWorld(t, http.StatusOK, hideTarget)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	ks, err := store.RefreshKillSwitch(cancelled)
	if err != nil {
		t.Fatalf("cancelled first request: %v", err)
	}
	if _, ok := ks.Jobs[killTarget.ID]; !ok || world.reads.Load() != 1 {
		t.Fatalf("the list was not read for a cancelled request (reads = %d)", world.reads.Load())
	}
	// Nothing reaches a cancelled visitor, and nothing is remembered wrongly.
	_, _ = store.Query(cancelled, FamilyQuery{Limit: 10})
	targetHidden(t, store, "on the request after a cancelled one")
}

// A source that accepts the request and never answers costs one bounded wait.
// Everyone who arrives meanwhile shares that one read, and nobody starts
// another until the retry is due.
func TestKillSwitchHangingSourceIsReadOnce(t *testing.T) {
	logged := captureLog(t)
	world, store := newKillWorld(t, http.StatusOK, hideTarget)
	world.mu.Lock()
	world.hang = true
	world.mu.Unlock()

	const visitors = 24
	started := time.Now()
	errs := make(chan error, visitors)
	for range visitors {
		go func() {
			_, err := store.Query(context.Background(), FamilyQuery{Limit: 10})
			errs <- err
		}()
	}
	for range visitors {
		if err := <-errs; !errors.Is(err, ErrKillSwitchUnavailable) {
			t.Fatalf("a visitor got %v, want ErrKillSwitchUnavailable", err)
		}
	}
	if waited := time.Since(started); waited > KillSwitchHTTPTimeout+2*time.Second {
		t.Fatalf("visitors waited %s on a hanging source", waited)
	}
	if got := world.reads.Load(); got != 1 {
		t.Fatalf("%d reads of a hanging source for %d visitors, want 1", got, visitors)
	}
	if !strings.Contains(logged.String(), "did not answer in time") {
		t.Errorf("the timeout was not logged as one: %q", logged.String())
	}
	// The next visitor is answered at once from the remembered failure.
	again := time.Now()
	if _, err := store.RefreshKillSwitch(context.Background()); !errors.Is(err, ErrKillSwitchUnavailable) {
		t.Fatalf("err = %v", err)
	}
	if time.Since(again) > time.Second || world.reads.Load() != 1 {
		t.Fatalf("the remembered failure was not used (reads = %d)", world.reads.Load())
	}
}

// Requests that arrive while the first read is under way wait for it and get
// its list: none of them is answered from "nothing to hide".
func TestKillSwitchConcurrentFirstRequestsShareOneRead(t *testing.T) {
	world, store := newKillWorld(t, http.StatusOK, hideTarget)
	hold := make(chan struct{})
	world.mu.Lock()
	world.hold = hold
	world.mu.Unlock()

	const visitors = 24
	shown := make(chan bool, visitors)
	for range visitors {
		go func() {
			detail, _, _ := store.Job(context.Background(), killTarget.ID)
			shown <- detail != nil
		}()
	}
	for world.reads.Load() == 0 {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond) // let the others queue behind the read
	close(hold)
	for range visitors {
		if <-shown {
			t.Fatal("a request that arrived during the first read was shown the hidden job")
		}
	}
	if got := world.reads.Load(); got != 1 {
		t.Fatalf("%d reads for %d simultaneous first requests, want 1", got, visitors)
	}
}

// Production today has no kill switch source. Nothing is read, nothing is
// hidden and nothing can fail, whatever the request or the network does.
func TestNoKillSwitchSourceNeverFails(t *testing.T) {
	logged := captureLog(t)
	for _, env := range []string{"", "  \t"} {
		t.Setenv("OPENINTERN_KILL_SWITCH_URL", env)
		t.Setenv("OPENINTERN_APPLY_HOSTS", "off")
		world := &killWorld{status: http.StatusInternalServerError, hang: true}
		world.dump, _ = json.Marshal(model.JobsDump{GeneratedAt: stamp(liveBase), Count: 2, Jobs: []model.DumpJob{killTarget, killOther}})
		world.ms.Store(liveBase.UnixMilli())
		store := NewStore(Options{
			DumpSource: "http://state.invalid/jobs.json",
			HTTPClient: &http.Client{Transport: world},
			Now:        world.now,
		})
		cancelled, cancel := context.WithCancel(context.Background())
		cancel()
		for _, ctx := range []context.Context{context.Background(), cancelled} {
			ks, err := store.RefreshKillSwitch(ctx)
			if err != nil {
				t.Fatalf("env %q: %v", env, err)
			}
			if ks.Jobs == nil || len(ks.Jobs)+len(ks.Companies)+len(ks.Hosts) != 0 || ks.Maintenance || ks.Message != nil {
				t.Fatalf("env %q: not an empty kill switch: %+v", env, ks)
			}
		}
		for _, step := range []time.Duration{0, KillSwitchRetryInterval, KillSwitchRefreshInterval, 24 * time.Hour} {
			world.advance(step)
			for name, check := range seenBy(store, killTarget) {
				if !check() {
					t.Fatalf("env %q: %s does not show a job with no kill switch configured", env, name)
				}
			}
		}
		if got := world.reads.Load(); got != 0 {
			t.Fatalf("env %q: %d reads of a kill switch that is not configured", env, got)
		}
	}
	if strings.Contains(logged.String(), "kill switch") {
		t.Errorf("logged with no kill switch configured: %q", logged.String())
	}
}
