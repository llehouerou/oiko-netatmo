package oikonetatmo

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/oauth2"

	"github.com/llehouerou/oiko/bridge"
	"github.com/llehouerou/oiko/bridge/bridgetest"
	"github.com/llehouerou/oiko/bridge/store"
)

// TestNetatmo follows a getstationsdata response recorded on a real account,
// its identifiers and names replaced, through Netatmo going away and coming
// back, and through the refreshes that rotate the refresh token.
func TestNetatmo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		recorded, err := os.ReadFile("testdata/getstationsdata.json")
		if err != nil {
			t.Fatal(err)
		}
		netatmo := &fakeNetatmo{stations: recorded, generation: 1}
		env := bridgetest.Env(t, "netatmo", `{"clientId": "id", "clientSecretFile": "`+secretFile(t)+`"}`)
		tokenPath := filepath.Join(env.DataDir, "token.json")
		if err := os.WriteFile(tokenPath, []byte(`{"refresh_token": "r1"}`), 0o600); err != nil { // seeded by hand
			t.Fatal(err)
		}
		b, err := open(env)
		if err != nil {
			t.Fatal(err)
		}
		b.(*Bridge).client.Transport = network{"api.netatmo.com": netatmo}
		h := bridgetest.New(b)
		go b.Run(t.Context(), h.Port())
		synctest.Wait()

		if !h.Online() || !h.Replayed() {
			t.Fatalf("online %v, replayed %v: want both", h.Online(), h.Replayed())
		}
		assertToken(t, tokenPath, "r2") // saved before it was used

		var names []string
		for _, d := range h.Devices() {
			names = append(names, d.NativeAddress+" "+d.Name+" "+d.Model+" "+d.Vendor)
		}
		if want := []string{
			"70:ee:50:00:00:01 Indoor NAMain Netatmo",
			"03:00:00:00:00:02 Bedroom 1 NAModule4 Netatmo",
			"03:00:00:00:00:03 Bedroom 2 NAModule4 Netatmo",
			"05:00:00:00:00:04 Rain NAModule3 Netatmo",
			"02:00:00:00:00:05 Outdoor NAModule1 Netatmo",
		}; !slices.Equal(names, want) {
			t.Errorf("devices = %q, want %q", names, want)
		}
		// Each reading is dated at its module's time_utc, when it measured it.
		for _, c := range []struct {
			addr, fn, capability string
			want                 any
			at                   int64
		}{
			{"70:ee:50:00:00:01", "co2", "co2", 518.0, 1790877590},
			{"70:ee:50:00:00:01", "pressure", "pressure", 1021.7, 1790877590},
			{"02:00:00:00:00:05", "temperature", "temperature", 23.7, 1790877579},
			{"02:00:00:00:00:05", "", "battery", 32.0, 1790877579},
		} {
			got, _ := h.Value(c.addr, c.fn, c.capability)
			if got.Data != c.want {
				t.Errorf("%s/%s/%s = %v, want %v", c.addr, c.fn, c.capability, got.Data, c.want)
			}
			if !got.At.Equal(time.Unix(c.at, 0)) {
				t.Errorf("%s/%s/%s measured at %v, want the module's time_utc %v", c.addr, c.fn, c.capability, got.At, time.Unix(c.at, 0))
			}
		}
		if v, ok := h.Value("03:00:00:00:00:03", "", "battery"); ok {
			t.Errorf("unreachable module's battery = %v, want unknown: stale", v.Data)
		}
		for addr, want := range map[string]bridge.Availability{"03:00:00:00:00:02": bridge.Online, "05:00:00:00:00:04": bridge.Offline} {
			if got := h.Availability(addr); got != want {
				t.Errorf("%s: %s, want %s", addr, got, want)
			}
		}
		if err := h.Command("70:ee:50:00:00:01", "temperature", map[string]any{"temperature": 20.0}); !errors.Is(err, bridgetest.ErrRefused) {
			t.Errorf("command: %v, want ErrRefused: nothing is settable", err)
		}

		// Netatmo answers 503 at the next poll: offline, and tried again 15 s on.
		netatmo.setDown(true)
		time.Sleep(pollEvery)
		synctest.Wait()
		if h.Online() || h.Availability("03:00:00:00:00:02") != bridge.Unknown {
			t.Errorf("Netatmo down: online %v, module %s; want offline, unknown", h.Online(), h.Availability("03:00:00:00:00:02"))
		}
		netatmo.setDown(false)
		time.Sleep(backoff(0))
		synctest.Wait()
		if !h.Online() || h.Availability("03:00:00:00:00:02") != bridge.Online {
			t.Errorf("Netatmo back: online %v, module %s; want online, online", h.Online(), h.Availability("03:00:00:00:00:02"))
		}

		// The access token lasts 3 h: the poll after it refreshes it, and the
		// rotated refresh token is saved.
		time.Sleep(3 * time.Hour)
		synctest.Wait()
		assertToken(t, tokenPath, "r3")
		if !h.Online() {
			t.Error("offline after a refresh")
		}
	})
}

// A failed poll is tried again soon, then less and less often, never less
// often than a poll.
func TestBackoff(t *testing.T) {
	var waits []time.Duration
	for w := time.Duration(0); len(waits) < 7; {
		w = backoff(w)
		waits = append(waits, w)
	}
	want := []time.Duration{15 * time.Second, 30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute, pollEvery, pollEvery}
	if !slices.Equal(waits, want) {
		t.Fatalf("waits = %v, want %v", waits, want)
	}
}

// TestOpen creates the Bridge as Oiko does, from its section and the token in
// its data directory: the one seeded by hand, or the one the Bridge rewrote.
func TestOpen(t *testing.T) {
	secret := secretFile(t)
	config := `{"clientId": "id", "clientSecretFile": "` + secret + `"}`

	for _, c := range []struct {
		name, config, token, err string // err: in the error; "" for none
	}{
		{"seeded", config, `{"refresh_token": "r1"}`, ""},
		{"rewritten", config, `{"format": 1, "data": {"refresh_token": "r2"}}`, ""},
		{"no token", config, "", "no token"},
		{"newer token", config, `{"format": 2, "data": {"refresh_token": "r2"}}`, "newer"},
		{"no clientId", `{"clientSecretFile": "` + secret + `"}`, `{"refresh_token": "r1"}`, "clientId is required"},
		{"no secret", `{"clientId": "id", "clientSecretFile": "/nonexistent"}`, `{"refresh_token": "r1"}`, "/nonexistent"},
		{"unknown key", `{"clientId": "id", "clientSecretFile": "` + secret + `", "clientSecret": "s"}`, `{"refresh_token": "r1"}`, "clientSecret"},
	} {
		t.Run(c.name, func(t *testing.T) {
			env := bridgetest.Env(t, "netatmo", c.config)
			if c.token != "" {
				if err := os.WriteFile(filepath.Join(env.DataDir, "token.json"), []byte(c.token), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			_, err := open(env)
			if c.err == "" && err != nil || c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)) {
				t.Errorf("err = %v, want one about %q", err, c.err)
			}
		})
	}
}

// TestManifest checks the catalogue's manifest: the types registered, each
// with a description and an example section made of config's keys only (it
// names a secret file that isn't there, so New would refuse it).
func TestManifest(t *testing.T) {
	data, err := os.ReadFile("oiko-bridge.json")
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Types map[string]struct {
			Description string
			Config      json.RawMessage
		}
	}
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	types := bridge.Types()
	if len(m.Types) != len(types) {
		t.Errorf("manifest types: %d, registered: %v", len(m.Types), types)
	}
	for _, r := range types {
		typ, ok := m.Types[r.Type]
		if !ok {
			t.Errorf("type %s missing from the manifest", r.Type)
			continue
		}
		var c config
		if err := bridgetest.Env(t, r.Type, string(typ.Config)).Decode(&c); err != nil || typ.Description == "" {
			t.Errorf("type %s: example section: %v; description %q", r.Type, err, typ.Description)
		}
	}
}

func secretFile(t *testing.T) string {
	path := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(path, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func assertToken(t *testing.T, path, refresh string) {
	t.Helper()
	var saved oauth2.Token
	if err := store.Load(path, tokenFormat, &saved); err != nil || saved.RefreshToken != refresh {
		t.Errorf("saved token %+v, %v: want refresh token %s", saved, err, refresh)
	}
}

// fakeNetatmo is Netatmo's API: its token endpoint, which rotates the
// refresh token on each refresh as Netatmo does, and getstationsdata.
type fakeNetatmo struct {
	mu         sync.Mutex
	stations   []byte
	generation int  // the valid tokens are r<generation> and a<generation>
	down       bool // answering 503
}

func (f *fakeNetatmo) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case f.down:
		http.Error(w, `{"error":{"code":503,"message":"Service unavailable"}}`, http.StatusServiceUnavailable)
	case r.Method == http.MethodPost && r.URL.Path == "/oauth2/token":
		if r.FormValue("refresh_token") != fmt.Sprintf("r%d", f.generation) || r.FormValue("client_secret") != "secret" {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		f.generation++
		fmt.Fprintf(w, `{"access_token":"a%d","refresh_token":"r%d","expires_in":10800}`, f.generation, f.generation)
	case r.Method == http.MethodGet && r.URL.Path == "/api/getstationsdata":
		if r.Header.Get("Authorization") != fmt.Sprintf("Bearer a%d", f.generation) {
			http.Error(w, `{"error":{"code":2,"message":"Invalid access token"}}`, http.StatusForbidden)
			return
		}
		w.Write(f.stations)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeNetatmo) setDown(down bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.down = down
}

// network is an in-memory internet, an http.RoundTripper: each host's handler
// answers its requests, with no socket, so synctest.Wait sees the Bridge idle
// and the poll's timer fast-forwards. Any other host is unreachable.
type network map[string]http.Handler

func (n network) RoundTrip(r *http.Request) (*http.Response, error) {
	h, ok := n[r.URL.Host]
	if !ok {
		return nil, errors.New("connection refused")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Result(), nil
}
