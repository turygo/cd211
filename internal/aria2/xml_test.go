package aria2

import (
	"encoding/xml"
	"net/http"
	"reflect"
	"strings"
	"testing"
)

func TestRPCWireArrAddTorrent(t *testing.T) {
	const payload = `<methodCall>
  <methodName>aria2.addTorrent</methodName>
  <params>
    <param>
      <value>
        <string>token:rpc-secret</string>
      </value>
    </param>
    <param>
      <value>
        <base64>ZDRpbmZvZGVl</base64>
      </value>
    </param>
    <param>
      <value>
        <array>
          <data />
        </array>
      </value>
    </param>
    <param>
      <value>
        <struct>
          <member>
            <name>dir</name>
            <value>/downloads/TV &amp; Anime</value>
          </member>
        </struct>
      </value>
    </param>
  </params>
</methodCall>`
	const gid = "fedcba9876543210"
	w := runWireFixture(t, true, payload, int64(len(payload)), func(method string, params []any) (any, *fault) {
		want := []any{"token:rpc-secret", "ZDRpbmZvZGVl", []any{}, map[string]any{"dir": "/downloads/TV & Anime"}}
		if method != "aria2.addTorrent" || !reflect.DeepEqual(params, want) {
			t.Fatalf("dispatch = %q, %#v", method, params)
		}
		return gid, nil
	})
	var res struct {
		XMLName xml.Name `xml:"methodResponse"`
		GID     string   `xml:"params>param>value>string"`
	}
	if err := xml.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "text/xml; charset=utf-8" || res.GID != gid {
		t.Fatalf("response = %d, %q, %s", w.Code, w.Header().Get("Content-Type"), w.Body)
	}
}

func TestRPCWireArrTellStopped(t *testing.T) {
	const payload = `<methodCall>
  <methodName>aria2.tellStopped</methodName>
  <params>
    <param>
      <value>
        <string>token:rpc-secret</string>
      </value>
    </param>
    <param>
      <value>
        <int>0</int>
      </value>
    </param>
    <param>
      <value>
        <int>10240</int>
      </value>
    </param>
  </params>
</methodCall>`
	const path = `/downloads/TV & Anime/<Title> "episode".mkv`
	w := runWireFixture(t, true, payload, 1024, func(method string, params []any) (any, *fault) {
		if method != "aria2.tellStopped" || !reflect.DeepEqual(params, []any{"token:rpc-secret", float64(0), float64(10240)}) {
			t.Fatalf("dispatch = %q, %#v", method, params)
		}
		return []any{map[string]any{"status": "complete", "files": []any{map[string]any{"path": path}}}}, nil
	})
	var res struct {
		XMLName xml.Name `xml:"methodResponse"`
		Items   []struct {
			Members []struct {
				Name  string `xml:"name"`
				Text  string `xml:"value>string"`
				Files []struct {
					Name string `xml:"name"`
					Path string `xml:"value>string"`
				} `xml:"value>array>data>value>struct>member"`
			} `xml:"struct>member"`
		} `xml:"params>param>value>array>data>value"`
	}
	if err := xml.Unmarshal(w.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || len(res.Items) != 1 {
		t.Fatalf("response = %d, %s", w.Code, w.Body)
	}
	var status, filePath string
	for _, member := range res.Items[0].Members {
		switch member.Name {
		case "status":
			status = member.Text
		case "files":
			if len(member.Files) == 1 && member.Files[0].Name == "path" {
				filePath = member.Files[0].Path
			}
		}
	}
	if status != "complete" || filePath != path {
		t.Fatalf("Arr status = %q, path = %q", status, filePath)
	}
}

func TestRPCWireXMLFaults(t *testing.T) {
	const call = `<methodCall><methodName>aria2.tellStopped</methodName>`
	const param = `<params><param><value>`
	const end = `</value></param></params></methodCall>`
	for _, tt := range []struct {
		name    string
		payload string
		code    int
	}{
		{"empty document", "", -32700},
		{"invalid XML", call + param + `<string>token:rpc-secret</int>` + end, -32700},
		{"extra root", call + `</methodCall><methodCall/>`, -32700},
		{"invalid method call", `<methodResponse><methodName>aria2.tellStopped</methodName></methodResponse>`, -32600},
		{"malformed method call", call + `<methodName>aria2.remove</methodName></methodCall>`, -32600},
		{"unsupported type", call + param + `<dateTime.iso8601>2026</dateTime.iso8601>` + end, -32602},
		{"out-of-range integer", call + param + `<i4>2147483648</i4>` + end, -32602},
		{"mixed typed value", call + param + `token:rpc-secret<string>0</string>` + end, -32602},
		{"extra parameter value", call + param + `token:rpc-secret</value><value>0` + end, -32602},
		{"nesting limit", call + param + strings.Repeat(`<array><data><value>`, 10) + `x` + strings.Repeat(`</value></data></array>`, 10) + end, -32700},
	} {
		t.Run(tt.name, func(t *testing.T) {
			w := runWireFixture(t, true, tt.payload, 2048, nil)
			code, message := readWireXMLFault(t, w.Body.Bytes())
			if w.Code != http.StatusOK || code != tt.code || message == "" || strings.Contains(message, "rpc-secret") {
				t.Fatalf("fault = %d, %s", w.Code, w.Body)
			}
		})
	}

	w := runWireFixture(t, true, xml.Header+call+param+`<i4>-1</i4>`+end, 2048, func(method string, params []any) (any, *fault) {
		if method != "aria2.tellStopped" || !reflect.DeepEqual(params, []any{float64(-1)}) {
			t.Fatalf("dispatch = %q, %#v", method, params)
		}
		return nil, &fault{1, "Bad option <dir> & path"}
	})
	code, message := readWireXMLFault(t, w.Body.Bytes())
	if w.Code != http.StatusOK || code != 1 || message != "Bad option <dir> & path" {
		t.Fatalf("dispatch fault = %d, %s", w.Code, w.Body)
	}
}

func readWireXMLFault(t *testing.T, body []byte) (int, string) {
	t.Helper()
	var res struct {
		XMLName xml.Name  `xml:"methodResponse"`
		Params  *struct{} `xml:"params"`
		Fault   []struct {
			Name    string  `xml:"name"`
			Code    *int    `xml:"value>int"`
			Message *string `xml:"value>string"`
		} `xml:"fault>value>struct>member"`
	}
	if err := xml.Unmarshal(body, &res); err != nil {
		t.Fatal(err)
	}
	if res.Params != nil || len(res.Fault) != 2 {
		t.Fatalf("expected only a fault, got %s", body)
	}
	var code *int
	var message *string
	for _, member := range res.Fault {
		switch member.Name {
		case "faultCode":
			code = member.Code
		case "faultString":
			message = member.Message
		}
	}
	if code == nil || message == nil {
		t.Fatalf("expected integer code and string message, got %s", body)
	}
	return *code, *message
}
