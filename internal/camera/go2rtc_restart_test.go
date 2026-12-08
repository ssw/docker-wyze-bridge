package camera

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rs/zerolog"

	"github.com/IDisposable/docker-wyze-bridge/internal/config"
	"github.com/IDisposable/docker-wyze-bridge/internal/go2rtcmgr"
	"github.com/IDisposable/docker-wyze-bridge/internal/testutil"
	"github.com/IDisposable/docker-wyze-bridge/internal/wyzeapi"
)

// When go2rtc crashes (as v1.9.14 did on a nil DTLS conn), the bridge
// restarts it, and the new process has none of the streams the bridge
// added at runtime. Every camera must get its stream back, whatever state
// the bridge had it in, without waiting for backoff or the next discovery.
//
// This runs the real process manager against a fake go2rtc: this test
// binary re-run as a child process (TestFakeGo2RTCProcess), serving
// go2rtc's streams API on its usual port with in-memory state, so a
// restart really does start empty.
func TestGo2RTCCrash_EveryCameraGetsItsStreamBack(t *testing.T) {
	testutil.LockGo2RTCPort(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Gwell publish-only slots come from go2rtc's config file, which the
	// new process reads; the fake stands in for that with a preseed.
	proc := startFakeGo2RTC(t, ctx, "window_cam")
	api := go2rtcmgr.NewAPIClient(proc.APIURL(), zerolog.Nop())

	cfg := &config.Config{
		Quality:         "hd",
		Audio:           true,
		CamOverrides:    make(map[string]config.CamOverride),
		RefreshInterval: 30 * time.Minute,
		GwellEnabled:    true,
	}
	wapi := wyzeapi.NewClient(wyzeapi.Credentials{}, "test", zerolog.Nop())
	mgr := NewManager(cfg, wapi, api, zerolog.Nop())

	tutk := func(name, mac, ip string) *Camera {
		return NewCamera(wyzeapi.CameraInfo{
			Name: name, MAC: mac, LanIP: ip, Model: "HL_CAM4",
			P2PID: "UID0123456789012345" + mac[len(mac)-1:], ENR: "enr", DTLS: true,
		}, "hd", true, false)
	}
	frontDoor := tutk("front_door", "AABB01", "10.0.0.1")
	bookshelf := tutk("bookshelf", "AABB02", "10.0.0.2")
	growLight := tutk("grow_light", "AABB03", "10.0.0.3")
	window := NewCamera(wyzeapi.CameraInfo{
		Name: "window_cam", MAC: "AABB04", Model: "GW_WC", LanIP: "10.0.0.4",
	}, "hd", true, false)
	for _, c := range []*Camera{frontDoor, bookshelf, growLight, window} {
		mgr.cameras[c.Name()] = c
	}

	mgr.ConnectAll(ctx)
	for _, c := range []*Camera{frontDoor, bookshelf, growLight, window} {
		if c.GetState() != StateStreaming {
			t.Fatalf("%s: state %v after ConnectAll, want Streaming", c.Name(), c.GetState())
		}
	}

	// The states cameras were in on the Green when go2rtc kept crashing:
	// one streaming, one that just failed a reconnect (backoff 160 s), one
	// offline until the next discovery refresh.
	bookshelf.SetState(StateError)
	bookshelf.ErrorCount = 5
	growLight.SetState(StateOffline)

	restarted := make(chan struct{})
	var once sync.Once
	proc.OnRestart(func() {
		mgr.ReconnectAll(ctx)
		once.Do(func() { close(restarted) })
	})

	crashFakeGo2RTC(t)

	select {
	case <-restarted:
	case <-time.After(20 * time.Second):
		t.Fatal("go2rtc was not restarted, or the restart hook never ran")
	}

	streams, err := api.ListStreams(ctx)
	if err != nil {
		t.Fatalf("list streams on the restarted go2rtc: %v", err)
	}
	for _, c := range []*Camera{frontDoor, bookshelf, growLight} {
		s, ok := streams[c.Name()]
		if !ok || len(s.Producers) == 0 || !strings.HasPrefix(s.Producers[0].URL, "wyze://") {
			t.Errorf("%s: no wyze:// stream on the restarted go2rtc (got %+v)", c.Name(), s)
		}
		if c.GetState() != StateStreaming {
			t.Errorf("%s: state %v, want Streaming", c.Name(), c.GetState())
		}
	}

	// The Gwell slot survives from the config file; re-PUTting it would
	// kick gwell-proxy's publish.
	if _, ok := streams["window_cam"]; !ok {
		t.Error("window_cam: preseeded Gwell slot missing")
	}
	if n := fakeGo2RTCPuts(t)["window_cam"]; n != 0 {
		t.Errorf("window_cam: re-added %d time(s) after the restart; Gwell slots must be left alone", n)
	}

	// And the health check, which runs every 30 s, finds nothing to fix.
	mgr.HealthCheck(ctx)
	for _, c := range []*Camera{frontDoor, bookshelf, growLight} {
		if c.GetState() != StateStreaming {
			t.Errorf("%s: health check moved it to %v", c.Name(), c.GetState())
		}
	}
}

const fakeGo2RTCURL = "http://127.0.0.1:1984"

// startFakeGo2RTC runs the fake go2rtc under the real process manager and
// waits until its API answers.
func startFakeGo2RTC(t *testing.T, ctx context.Context, preseed ...string) *go2rtcmgr.Manager {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "go2rtc")
	body := fmt.Sprintf("#!/bin/sh\nexec env FAKE_GO2RTC_PROCESS=1 FAKE_GO2RTC_PRESEED=%s %q -test.run='^TestFakeGo2RTCProcess$'\n",
		strings.Join(preseed, ","), os.Args[0])
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}

	proc := go2rtcmgr.NewManager(script, filepath.Join(dir, "go2rtc.yaml"), zerolog.Nop())
	if err := proc.Start(ctx); err != nil {
		t.Fatalf("start fake go2rtc: %v", err)
	}
	if err := proc.WaitReady(ctx, 10*time.Second); err != nil {
		t.Fatalf("fake go2rtc: %v", err)
	}
	return proc
}

// crashFakeGo2RTC makes the fake exit with status 2, as a Go panic does.
func crashFakeGo2RTC(t *testing.T) {
	t.Helper()
	resp, err := http.Post(fakeGo2RTCURL+"/test/crash", "", nil)
	if err != nil {
		t.Fatalf("crash fake go2rtc: %v", err)
	}
	resp.Body.Close()
}

// fakeGo2RTCPuts returns how many times each stream was added to the
// running fake process.
func fakeGo2RTCPuts(t *testing.T) map[string]int {
	t.Helper()
	resp, err := http.Get(fakeGo2RTCURL + "/test/puts")
	if err != nil {
		t.Fatalf("read fake go2rtc puts: %v", err)
	}
	defer resp.Body.Close()
	puts := map[string]int{}
	if err := json.NewDecoder(resp.Body).Decode(&puts); err != nil {
		t.Fatal(err)
	}
	return puts
}

// TestFakeGo2RTCProcess is the fake go2rtc's main, not a test: it only
// does anything when startFakeGo2RTC runs this binary as a child process.
func TestFakeGo2RTCProcess(t *testing.T) {
	if os.Getenv("FAKE_GO2RTC_PROCESS") != "1" {
		t.Skip("helper process for TestGo2RTCCrash_EveryCameraGetsItsStreamBack")
	}

	var mu sync.Mutex
	streams := map[string]string{} // name → source URL
	puts := map[string]int{}
	for _, name := range strings.Split(os.Getenv("FAKE_GO2RTC_PRESEED"), ",") {
		if name != "" {
			streams[name] = ""
		}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/streams", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		name := r.URL.Query().Get("name")
		switch r.Method {
		case http.MethodGet:
			out := map[string]*go2rtcmgr.StreamInfo{}
			for n, src := range streams {
				info := &go2rtcmgr.StreamInfo{Name: n}
				if src != "" {
					info.Producers = []go2rtcmgr.ProducerInfo{{URL: src}}
				}
				out[n] = info
			}
			_ = json.NewEncoder(w).Encode(out)
		case http.MethodPut:
			streams[name] = r.URL.Query().Get("src")
			puts[name]++
		case http.MethodDelete:
			delete(streams, name)
		}
	})
	mux.HandleFunc("/test/puts", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		_ = json.NewEncoder(w).Encode(puts)
	})
	mux.HandleFunc("/test/crash", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		go func() {
			time.Sleep(50 * time.Millisecond) // let the response go out
			os.Exit(2)
		}()
	})

	srv := &http.Server{Addr: "127.0.0.1:1984", Handler: mux}
	if err := srv.ListenAndServe(); err != nil {
		fmt.Fprintln(os.Stderr, "fake go2rtc:", err)
		os.Exit(1)
	}
}
