package bridges

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeAuthd answers the link status endpoint after a short delay, counting
// requests and recording the identifier it was asked about.
type fakeAuthd struct {
	requests atomic.Int32
	mu       sync.Mutex
	asked    []string
}

func newAuthdBridge(t *testing.T) (*BaseBridge, *fakeAuthd) {
	t.Helper()
	f := &fakeAuthd{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.requests.Add(1)
		f.mu.Lock()
		f.asked = append(f.asked, r.URL.Query().Get("email"))
		f.mu.Unlock()
		time.Sleep(50 * time.Millisecond)
		_ = json.NewEncoder(w).Encode(map[string]any{"user_id": "u1", "authorized": true})
	}))
	t.Cleanup(srv.Close)
	b := &BaseBridge{
		Platform:     PlatformConfig{StatusPath: "/link/zulip/status", StatusParam: "email"},
		HTTPClient:   srv.Client(),
		AuthdURL:     srv.URL,
		ServiceToken: "svc",
		AuthCache:    make(map[string]*AuthStatus),
	}
	return b, f
}

func TestFetchAuthStatus_ConcurrentMissesShareOneRequest(t *testing.T) {
	b, f := newAuthdBridge(t)
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if id, ok := b.FetchAuthStatus(context.Background(), "a@example.com"); id != "u1" || !ok {
				t.Errorf("got %q %v", id, ok)
			}
		}()
	}
	wg.Wait()
	if n := f.requests.Load(); n != 1 {
		t.Fatalf("authd got %d requests for one user, want 1", n)
	}
}

func TestFetchAuthStatus_EscapesIdentifier(t *testing.T) {
	b, f := newAuthdBridge(t)
	b.FetchAuthStatus(context.Background(), "a+tag@example.com")
	if len(f.asked) != 1 || f.asked[0] != "a+tag@example.com" {
		t.Fatalf("authd was asked about %q", f.asked)
	}
}

func TestStoreAuthStatus_DropsExpiredEntries(t *testing.T) {
	b := &BaseBridge{AuthCache: make(map[string]*AuthStatus)}
	old := time.Now().Add(-2 * AuthStatusCacheTTL)
	for i := 0; i < authCachePruneAt; i++ {
		b.AuthCache[strconv.Itoa(i)] = &AuthStatus{CachedAt: old}
	}
	b.AuthCache["fresh"] = &AuthStatus{CachedAt: time.Now()}
	b.storeAuthStatus("new", &AuthStatus{CachedAt: time.Now()})
	if len(b.AuthCache) != 2 {
		t.Fatalf("cache has %d entries after pruning, want the 2 fresh ones", len(b.AuthCache))
	}
}
