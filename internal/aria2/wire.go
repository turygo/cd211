package aria2

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"unicode/utf8"
)

type fault struct {
	code    int
	message string
}

var (
	rpcParseError     = &fault{-32700, "Parse error"}
	rpcInvalidRequest = &fault{-32600, "Invalid Request"}
	rpcInvalidParams  = &fault{-32602, "Invalid params"}
	rpcInternalError  = &fault{-32603, "Internal error"}
)

func serveRPC(w http.ResponseWriter, r *http.Request, xmlMode bool, maxBytes int64, call func(method string, params []any) (any, *fault)) {
	var id json.RawMessage
	var result any
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBytes))
	problem := rpcParseError
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			http.Error(w, "Request too large", http.StatusRequestEntityTooLarge)
			return
		}
	} else {
		var method string
		var params []any
		if xmlMode {
			method, params, problem = decodeXMLCall(body)
		} else {
			id, method, params, problem = decodeJSONCall(body)
		}
		if problem == nil {
			result, problem = call(method, params)
		}
	}

	if xmlMode {
		response, err := encodeXMLResponse(result, problem)
		if err != nil {
			response, _ = encodeXMLResponse(nil, rpcInternalError)
		}
		w.Header().Set("Content-Type", "text/xml; charset=utf-8")
		_, _ = w.Write(response)
		return
	}

	response, err := encodeJSONResponse(id, result, problem)
	if err != nil {
		response, _ = encodeJSONResponse(id, nil, rpcInternalError)
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(response)
}

func decodeJSONCall(body []byte) (json.RawMessage, string, []any, *fault) {
	if !utf8.Valid(body) {
		return nil, "", nil, rpcParseError
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		var typeError *json.UnmarshalTypeError
		if errors.As(err, &typeError) {
			return nil, "", nil, rpcInvalidRequest
		}
		return nil, "", nil, rpcParseError
	}
	var version, method string
	id := fields["id"]
	if json.Unmarshal(fields["jsonrpc"], &version) != nil || version != "2.0" ||
		json.Unmarshal(fields["method"], &method) != nil || method == "" || !validJSONID(id) {
		return nil, "", nil, rpcInvalidRequest
	}
	var params []any
	if raw, ok := fields["params"]; ok {
		if raw[0] != '[' || json.Unmarshal(raw, &params) != nil {
			return id, "", nil, rpcInvalidParams
		}
	}
	return id, method, params, nil
}

func validJSONID(id json.RawMessage) bool {
	// 请求已通过语法验证，保留原始数字以免经浮点数转换后丢失精度。
	return len(id) > 0 && (id[0] == '"' || id[0] == '-' || id[0] >= '0' && id[0] <= '9')
}

func encodeJSONResponse(id json.RawMessage, result any, problem *fault) ([]byte, error) {
	type jsonRPCError struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	response := struct {
		Version string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  *any            `json:"result,omitempty"`
		Error   *jsonRPCError   `json:"error,omitempty"`
	}{Version: "2.0", ID: id}
	if problem == nil {
		response.Result = &result
	} else {
		response.Error = &jsonRPCError{Code: problem.code, Message: problem.message}
	}
	return json.Marshal(response)
}
