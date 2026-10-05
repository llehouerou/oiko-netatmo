package oikonetatmo

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/llehouerou/oiko/bridge"
	"github.com/llehouerou/oiko/bridge/bridgetest"
	"github.com/llehouerou/oiko/bridge/store"
)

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

// TestPollFeedsPort polls a getstationsdata response recorded on a real
// account, its identifiers and names replaced, through a token refresh that
// rotates the refresh token.
func TestPollFeedsPort(t *testing.T) {
	recorded, err := os.ReadFile("testdata/getstationsdata.json")
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /oauth2/token", func(w http.ResponseWriter, r *http.Request) {
		if r.FormValue("refresh_token") != "r1" || r.FormValue("client_secret") != "secret" {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"access_token":"a2","refresh_token":"r2","expires_in":10800}`))
	})
	mux.HandleFunc("GET /api/getstationsdata", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer a2" {
			http.Error(w, `{"error":{"code":2,"message":"Invalid access token"}}`, http.StatusForbidden)
			return
		}
		w.Write(recorded)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	tokenPath := filepath.Join(t.TempDir(), "token.json")
	b := newBridge(srv.URL, "id", "secret", &oauth2.Token{RefreshToken: "r1"}, tokenPath, slog.Default())
	h := bridgetest.New(b)
	b.port = h.Port()
	stations, err := b.fetch(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	var saved oauth2.Token
	if err := store.Load(tokenPath, tokenFormat, &saved); err != nil || saved.RefreshToken != "r2" {
		t.Fatalf("saved token %+v, %v: want the rotated refresh token", saved, err)
	}
	if h.Replayed() {
		t.Fatal("replayed before the first poll")
	}
	b.update(stations)
	if !h.Replayed() {
		t.Fatal("not replayed after the first poll")
	}
	if !h.Online() {
		t.Fatal("offline after a poll")
	}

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
}

// TestOpen creates the Bridge as Oiko does, from its section and the token in
// its data directory: the one seeded by hand, or the one Oiko rewrote.
func TestOpen(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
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
			b, err := open(env)
			switch {
			case c.err == "" && err != nil:
				t.Fatal(err)
			case c.err == "" && b == nil:
				t.Fatal("no Bridge")
			case c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)):
				t.Fatalf("err = %v, want one about %q", err, c.err)
			}
		})
	}
}

// TestManifest checks the catalogue's manifest: the types registered, and an
// example section made of Config's keys only.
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
	var types []string
	for _, r := range bridge.Types() {
		types = append(types, r.Type)
	}
	if len(m.Types) != len(types) {
		t.Errorf("manifest types: %d, registered: %q", len(m.Types), types)
	}
	for _, typ := range types {
		section, ok := m.Types[typ]
		if !ok {
			t.Errorf("type %s missing from the manifest", typ)
			continue
		}
		var c Config
		if err := (bridge.Env{Config: section.Config}).Decode(&c); err != nil {
			t.Errorf("type %s: example section: %v", typ, err)
		}
	}
}
