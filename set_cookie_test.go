package cache

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A cookie is meant for one client: a response that sets one is not
// stored, and the next response without a cookie is cached as usual.
func TestMiddlewareDoesNotCacheSetCookie(t *testing.T) {
	for _, tt := range []struct {
		name string
		opts []ClientOption
	}{
		{name: "default"},
		{name: "respect cache control", opts: []ClientOption{ClientWithRespectCacheControl()}},
		{name: "singleflight", opts: []ClientOption{ClientWithSingleflight()}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			client, err := NewClient(append([]ClientOption{
				ClientWithAdapter(&adapterMock{store: map[uint64][]byte{}}),
				ClientWithTTL(time.Minute),
			}, tt.opts...)...)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			handler := client.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				if calls == 1 {
					w.Header().Set("Set-Cookie", "session=alice")
				}
				w.Write([]byte("products"))
			}))
			for i, want := range []string{"session=alice", "", ""} {
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "http://x/products", nil))
				if got := w.Result().Header.Get("Set-Cookie"); got != want {
					t.Errorf("request %d: Set-Cookie = %q, want %q", i+1, got, want)
				}
			}
			if calls != 2 {
				t.Errorf("origin calls = %d, want 2", calls)
			}
		})
	}
}

// net/http sends header names written straight to the map as they are, and
// clients accept them in any case.
func TestMiddlewareDoesNotCacheNonCanonicalSetCookie(t *testing.T) {
	client, err := NewClient(
		ClientWithAdapter(&adapterMock{store: map[uint64][]byte{}}),
		ClientWithTTL(time.Minute),
	)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	server := httptest.NewServer(client.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header()["set-cookie"] = []string{"session=alice"}
		}
		w.Write([]byte("products"))
	})))
	defer server.Close()
	for i, want := range []string{"session=alice", ""} {
		resp, err := http.Get(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if got := resp.Header.Get("Set-Cookie"); got != want {
			t.Errorf("request %d: Set-Cookie = %q, want %q", i+1, got, want)
		}
	}
}

// Entries written by versions that stored Set-Cookie can outlive an
// upgrade in a persistent adapter. They must be replaced, not served.
func TestMiddlewareDoesNotServeStoredSetCookie(t *testing.T) {
	for _, tt := range []struct {
		name       string
		header     string
		expiration time.Time
	}{
		{name: "no expiration", header: "Set-Cookie"},
		{name: "fresh", header: "Set-Cookie", expiration: time.Now().Add(time.Hour)},
		{name: "stale while revalidate", header: "Set-Cookie", expiration: time.Now().Add(-time.Second)},
		{name: "non-canonical name", header: "set-cookie"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const url = "http://x/products"
			client, err := NewClient(
				ClientWithAdapter(&adapterMock{store: map[uint64][]byte{
					generateKey(url): Response{
						Value:      []byte("old"),
						Header:     http.Header{tt.header: {"session=alice"}},
						Expiration: tt.expiration,
					}.Bytes(),
				}}),
				ClientWithTTL(time.Minute),
				ClientWithStaleWhileRevalidate(time.Hour),
			)
			if err != nil {
				t.Fatal(err)
			}
			calls := 0
			handler := client.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls++
				w.Write([]byte("new"))
			}))
			for i := 0; i < 2; i++ {
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, url, nil))
				if got := w.Result().Header[tt.header]; len(got) != 0 || w.Body.String() != "new" {
					t.Errorf("request %d = %q with %s %q, want \"new\" without cookies", i+1, w.Body.String(), tt.header, got)
				}
			}
			if calls != 1 {
				t.Errorf("origin calls = %d, want 1", calls)
			}
		})
	}
}
