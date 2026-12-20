package aria2

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func TestRPCWireAutoBangumiTellStatus(t *testing.T) {
	const payload = `{"jsonrpc":"2.0","id":41,"method":"aria2.tellStatus","params":["token:rpc-secret","fedcba9876543210",["status"]]}`
	const expected = `{"jsonrpc":"2.0","id":41,"result":{"status":"complete"}}`
	w := runWireFixture(t, false, payload, int64(len(payload)), func(method string, params []any) (any, *fault) {
		if method != "aria2.tellStatus" || !reflect.DeepEqual(params, []any{"token:rpc-secret", "fedcba9876543210", []any{"status"}}) {
			t.Fatalf("dispatch = %q, %#v", method, params)
		}
		return map[string]any{"status": "complete"}, nil
	})
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/json" || w.Body.String() != expected {
		t.Fatalf("response = %d, %q, %s", w.Code, w.Header().Get("Content-Type"), w.Body)
	}
}

func TestRPCWireJSONIDsAndFaults(t *testing.T) {
	for _, tt := range []struct {
		name    string
		payload string
		id      string
		code    int
	}{
		{"truncated", `{"jsonrpc":"2.0","id":41,"method":"aria2.tellStopped","params":[`, `null`, -32700},
		{"trailing request", `{"jsonrpc":"2.0","id":41,"method":"aria2.tellStopped"}{}`, `null`, -32700},
		{"batch", `[{"jsonrpc":"2.0","id":41,"method":"aria2.tellStopped"}]`, `null`, -32600},
		{"notification", `{"jsonrpc":"2.0","method":"aria2.tellStopped"}`, `null`, -32600},
		{"null id", `{"jsonrpc":"2.0","id":null,"method":"aria2.tellStopped"}`, `null`, -32600},
		{"boolean id", `{"jsonrpc":"2.0","id":true,"method":"aria2.tellStopped"}`, `null`, -32600},
		{"wrong version", `{"jsonrpc":"1.0","id":41,"method":"aria2.tellStopped"}`, `null`, -32600},
		{"named params", `{"jsonrpc":"2.0","id":"arr-ab","method":"aria2.tellStopped","params":{"dir":"/private/download"}}`, `"arr-ab"`, -32602},
		{"null params", `{"jsonrpc":"2.0","id":9007199254740993,"method":"aria2.tellStopped","params":null}`, `9007199254740993`, -32602},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := runWireFixture(t, false, tt.payload, 1024, nil)
			var res struct {
				Version string          `json:"jsonrpc"`
				ID      json.RawMessage `json:"id"`
				Result  json.RawMessage `json:"result"`
				Error   struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil {
				t.Fatal(err)
			}
			if w.Code != http.StatusOK || res.Version != "2.0" || string(res.ID) != tt.id || res.Error.Code != tt.code || res.Result != nil || strings.Contains(w.Body.String(), "/private/download") {
				t.Fatalf("fault = %d, %s", w.Code, w.Body)
			}
		})
	}
}

func TestRPCWireOversizedNeverDispatches(t *testing.T) {
	for _, tt := range []struct {
		name    string
		xml     bool
		payload string
	}{
		{"json", false, `{"jsonrpc":"2.0","id":41,"method":"aria2.getVersion"} `},
		{"xml", true, `<methodCall><methodName>aria2.getVersion</methodName></methodCall> `},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := runWireFixture(t, tt.xml, tt.payload, int64(len(tt.payload)-1), nil)
			if w.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("response = %d, %s", w.Code, w.Body)
			}
		})
	}
}

func runWireFixture(t *testing.T, xmlMode bool, payload string, limit int64, call func(string, []any) (any, *fault)) *httptest.ResponseRecorder {
	t.Helper()
	if call == nil {
		call = func(method string, _ []any) (any, *fault) {
			t.Fatalf("invalid request dispatched %q", method)
			return nil, nil
		}
	}
	path := "/jsonrpc"
	if xmlMode {
		path = "/rpc"
	}
	w := httptest.NewRecorder()
	serveRPC(w, httptest.NewRequest(http.MethodPost, path, strings.NewReader(payload)), xmlMode, limit, call)
	return w
}
