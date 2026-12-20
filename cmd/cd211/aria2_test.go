package main

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/turygo/cd211/internal/domain"
	"github.com/turygo/cd211/internal/reconcile"
	"github.com/turygo/cd211/internal/session"
	"github.com/turygo/cd211/internal/store"
)

type rpcClock struct{ reconcile.RealClock }

func (rpcClock) Now() time.Time {
	return time.Date(2026, 12, 20, 17, 0, 0, 0, time.FixedZone("CST", 8*3600))
}

func TestAriaRuntimeFailureAndRemoval(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "test.sqlite")
	st, err := store.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := applyTestConfig(t)
	clock := rpcClock{}
	sessions, err := session.New(st, clock, rand.Reader, sessionTTL, sessionRefreshInterval, sessionCapacity)
	if err != nil {
		t.Fatal(err)
	}
	m := newManager(&switchHandler{}, st, sessions, clock, slog.New(slog.NewTextHandler(io.Discard, nil)))
	g, err := m.build(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer g.cancel()
	defer g.cloud.Close()
	cfg = g.cfg
	now := clock.Now().UTC()
	secret, err := st.GenerateRPCSecret(ctx, now)
	if err != nil {
		t.Fatal(err)
	}
	for _, cat := range []string{"tv", "anime"} {
		if _, err := st.UpsertCategory(ctx, domain.Category{Name: cat, CloudPath: "/torrents/" + cat, SavePath: filepath.Join(cfg.LocalRoot, cat), Enabled: true, CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	request := func(path, body string) string {
		t.Helper()
		res := httptest.NewRecorder()
		g.handler.ServeHTTP(res, httptest.NewRequest("POST", "/aria2/"+path, strings.NewReader(body)))
		if res.Code != 200 {
			t.Fatalf("%s returned %d", path, res.Code)
		}
		return res.Body.String()
	}
	xmlCall := func(method, args string) string {
		return request("tv/rpc", fmt.Sprintf(`<methodCall><methodName>aria2.%s</methodName><params><param><value><string>token:%s</string></value></param>%s</params></methodCall>`, method, secret, args))
	}
	jsonCall := func(cat, method string, args ...any) string {
		p := append([]any{"token:" + string(secret)}, args...)
		data, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		return request(cat+"/jsonrpc", fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"aria2.%s","params":%s}`, method, data))
	}
	torrent := base64.StdEncoding.EncodeToString([]byte("d4:infod6:lengthi12e4:name9:movie.exe12:piece lengthi16384e6:pieces20:01234567890123456789ee"))
	args := `<param><value><base64>` + torrent + `</base64></value></param><param><value><array><data/></array></value></param><param><value><struct/></value></param>`
	var added struct {
		GID string `xml:"params>param>value>string"`
	}
	resp := xmlCall("addTorrent", args)
	if err := xml.Unmarshal([]byte(resp), &added); err != nil || len(added.GID) != 16 {
		t.Fatalf("add: %s (%v)", resp, err)
	}
	if got := xmlCall("addTorrent", args); !strings.Contains(got, added.GID) {
		t.Fatalf("duplicate add: %s", got)
	}
	if got := jsonCall("anime", "tellStatus", added.GID); !strings.Contains(got, "GID not found") {
		t.Fatalf("category leak: %s", got)
	}
	for step := range 2 {
		if claimed, err := g.coord.Step(ctx); err != nil || !claimed {
			t.Fatalf("scheduler step %d: %v %v; %s", step, claimed, err, jsonCall("tv", "tellStatus", added.GID))
		}
	}
	page := `<param><value><int>0</int></value></param><param><value><int>10240</int></value></param>`
	stopped := xmlCall("tellStopped", page)
	if !strings.Contains(stopped, added.GID) || !strings.Contains(stopped, "<string>error</string>") || !strings.Contains(stopped, ".pending") {
		t.Fatalf("failed result: %s", stopped)
	}
	if got := jsonCall("tv", "tellStatus", added.GID, []string{"status"}); !strings.Contains(got, `"result":{"status":"error"}`) {
		t.Fatal(got)
	}
	// 模拟升级时冻结的任务。它不能重入 Arr 队列，AutoBangumi 仍须能按 GID 查到它。
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, "UPDATE aria2_tasks SET legacy = 1 WHERE gid = ?", added.GID); err != nil {
		t.Fatal(err)
	}
	for _, response := range []string{xmlCall("tellWaiting", page), xmlCall("tellStopped", page), xmlCall("tellActive", "")} {
		if strings.Contains(response, added.GID) || !strings.Contains(response, "<array>") {
			t.Fatalf("legacy task replay: %s", response)
		}
	}
	if got := xmlCall("addTorrent", args); !strings.Contains(got, "Duplicate torrent") {
		t.Fatal(got)
	}
	if got := jsonCall("tv", "tellStopped", 0, 1000); !strings.Contains(got, added.GID) {
		t.Fatal(got)
	}
	if got := xmlCall("removeDownloadResult", `<param><value><string>`+added.GID+`</string></value></param>`); !strings.Contains(got, "<string>OK</string>") {
		t.Fatal(got)
	}
	if got := jsonCall("tv", "tellStatus", added.GID); !strings.Contains(got, "GID not found") {
		t.Fatal(got)
	}
	magnet := []string{"magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567&dn=Episode"}
	if got := jsonCall("anime", "addUri", magnet, map[string]string{"dir": filepath.Join(cfg.LocalRoot, "tv")}); !strings.Contains(got, "Invalid params") {
		t.Fatal(got)
	}
	dir := filepath.Join(cfg.LocalRoot, "anime", "Show", "Season 1")
	var result struct{ Result string }
	got := jsonCall("anime", "addUri", magnet, map[string]string{"dir": dir})
	if err := json.Unmarshal([]byte(got), &result); err != nil || len(result.Result) != 16 {
		t.Fatal(got)
	}
	if got := jsonCall("anime", "tellWaiting", 0, 1000); !strings.Contains(got, `"dir":"`+dir+`"`) || !strings.Contains(got, result.Result) {
		t.Fatal(got)
	}
	if got := jsonCall("anime", "addUri", magnet); !strings.Contains(got, "Duplicate torrent") {
		t.Fatal(got)
	}
	if err := st.RevokeRPCSecret(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if got := jsonCall("anime", "tellActive"); !strings.Contains(got, "Unauthorized") {
		t.Fatal(got)
	}
}
