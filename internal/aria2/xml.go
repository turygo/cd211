package aria2

import (
	"bytes"
	"encoding/xml"
	"errors"
	"io"
	"strconv"
	"strings"
)

const xmlRPCMaxDepth = 32

func decodeXMLCall(body []byte) (string, []any, *fault) {
	body = bytes.TrimPrefix(body, []byte("\uFEFF"))
	p := xmlRPCReader{decoder: xml.NewDecoder(bytes.NewReader(body))}
	p.documentStart()
	p.open("methodName")
	method := p.text()
	if method == "" || strings.TrimSpace(method) != method {
		p.invalid()
	}

	var params []any
	if start := p.element(); start.Name.Local != "" {
		p.require(start, "params")
		p.inParams = true
		for start := p.element(); start.Name.Local != ""; start = p.element() {
			p.require(start, "param")
			p.open("value")
			params = append(params, p.value())
			p.close()
		}
		p.inParams = false
		p.close()
	}
	p.documentEnd()
	return method, params, p.problem
}

// 记录首个解码错误，后续操作随即停止读取和分派。
type xmlRPCReader struct {
	decoder  *xml.Decoder
	problem  *fault
	depth    int
	inParams bool
}

func (p *xmlRPCReader) invalid() {
	if p.problem == nil {
		p.problem = rpcInvalidRequest
		if p.inParams {
			p.problem = rpcInvalidParams
		}
	}
}

func (p *xmlRPCReader) token() xml.Token {
	if p.problem != nil {
		return nil
	}
	token, err := p.decoder.Token()
	if err != nil {
		if err != io.EOF {
			p.problem = rpcParseError
		}
		return nil
	}
	switch token.(type) {
	case xml.StartElement:
		p.depth++
		if p.depth > xmlRPCMaxDepth {
			p.problem = rpcParseError
			return nil
		}
	case xml.EndElement:
		p.depth--
	case xml.Directive:
		p.problem = rpcParseError
		return nil
	}
	return token
}

func (p *xmlRPCReader) content() xml.Token {
	for {
		token := p.token()
		if _, comment := token.(xml.Comment); !comment {
			return token
		}
	}
}

func (p *xmlRPCReader) documentStart() {
	for first := true; ; first = false {
		switch token := p.token().(type) {
		case xml.StartElement:
			p.require(token, "methodCall")
			return
		case xml.CharData:
			if len(bytes.Trim(token, " \t\r\n")) == 0 {
				continue
			}
		case xml.Comment:
			continue
		case xml.ProcInst:
			if token.Target != "xml" || first {
				continue
			}
		}
		p.problem = rpcParseError
		return
	}
}

func (p *xmlRPCReader) documentEnd() {
	for p.problem == nil {
		switch token := p.content().(type) {
		case nil:
			return
		case xml.CharData:
			if len(bytes.Trim(token, " \t\r\n")) == 0 {
				continue
			}
		case xml.ProcInst:
			if token.Target != "xml" {
				continue
			}
		}
		p.problem = rpcParseError
	}
}

func (p *xmlRPCReader) require(start xml.StartElement, name string) {
	if start.Name.Local != name || start.Name.Space != "" || len(start.Attr) != 0 {
		p.invalid()
	}
}

func (p *xmlRPCReader) open(name string) {
	p.require(p.element(), name)
}

func (p *xmlRPCReader) close() {
	if start := p.element(); start.Name.Local != "" {
		p.invalid()
	}
}

func (p *xmlRPCReader) element() xml.StartElement {
	for {
		switch token := p.content().(type) {
		case xml.StartElement:
			return token
		case xml.EndElement:
			return xml.StartElement{}
		case xml.CharData:
			if len(bytes.Trim(token, " \t\r\n")) == 0 {
				continue
			}
		}
		p.invalid()
		return xml.StartElement{}
	}
}

func (p *xmlRPCReader) text() string {
	var text strings.Builder
	for {
		switch token := p.content().(type) {
		case xml.CharData:
			_, _ = text.Write(token)
		case xml.EndElement:
			return text.String()
		default:
			p.invalid()
			return ""
		}
	}
}

func (p *xmlRPCReader) value() any {
	var text strings.Builder
	for {
		switch token := p.content().(type) {
		case xml.CharData:
			_, _ = text.Write(token)
		case xml.EndElement:
			return text.String()
		case xml.StartElement:
			if strings.Trim(text.String(), " \t\r\n") != "" || token.Name.Space != "" || len(token.Attr) != 0 {
				p.invalid()
				return nil
			}
			value := p.typedValue(token.Name.Local)
			p.close()
			return value
		default:
			p.invalid()
			return nil
		}
	}
}

func (p *xmlRPCReader) typedValue(kind string) any {
	switch kind {
	case "string", "base64":
		return p.text()
	case "int", "i4":
		n, err := strconv.ParseInt(strings.TrimSpace(p.text()), 10, 32)
		if err != nil {
			p.invalid()
			return nil
		}
		return float64(n)
	case "array":
		items := []any{}
		p.open("data")
		for start := p.element(); start.Name.Local != ""; start = p.element() {
			p.require(start, "value")
			items = append(items, p.value())
		}
		p.close()
		return items
	case "struct":
		members := map[string]any{}
		for start := p.element(); start.Name.Local != ""; start = p.element() {
			p.require(start, "member")
			p.open("name")
			name := p.text()
			if _, duplicate := members[name]; duplicate {
				p.invalid()
				return nil
			}
			p.open("value")
			members[name] = p.value()
			p.close()
		}
		return members
	default:
		p.invalid()
		return nil
	}
}

func encodeXMLResponse(result any, problem *fault) ([]byte, error) {
	var body bytes.Buffer
	body.WriteString(xml.Header)
	enc := xml.NewEncoder(&body)
	err := xmlRPCElement(enc, "methodResponse", func() error {
		if problem != nil {
			return xmlRPCElement(enc, "fault", func() error {
				return encodeXMLValue(enc, map[string]any{"faultCode": problem.code, "faultString": problem.message}, 2)
			})
		}
		return xmlRPCElement(enc, "params", func() error {
			return xmlRPCElement(enc, "param", func() error {
				return encodeXMLValue(enc, result, 3)
			})
		})
	})
	if err != nil {
		return nil, err
	}
	if err := enc.Flush(); err != nil {
		return nil, err
	}
	return body.Bytes(), nil
}

func encodeXMLValue(enc *xml.Encoder, value any, depth int) error {
	maxDepth := depth + 2
	if _, array := value.([]any); array {
		maxDepth++
	}
	if maxDepth > xmlRPCMaxDepth {
		return errors.New("XML-RPC result exceeds depth limit")
	}
	return xmlRPCElement(enc, "value", func() error {
		switch v := value.(type) {
		case string:
			return enc.EncodeElement(v, xml.StartElement{Name: xml.Name{Local: "string"}})
		case int:
			return enc.EncodeElement(v, xml.StartElement{Name: xml.Name{Local: "int"}})
		case []any:
			return xmlRPCElement(enc, "array", func() error {
				return xmlRPCElement(enc, "data", func() error {
					for _, item := range v {
						if err := encodeXMLValue(enc, item, depth+3); err != nil {
							return err
						}
					}
					return nil
				})
			})
		case map[string]any:
			return xmlRPCElement(enc, "struct", func() error {
				for name, member := range v {
					err := xmlRPCElement(enc, "member", func() error {
						if err := enc.EncodeElement(name, xml.StartElement{Name: xml.Name{Local: "name"}}); err != nil {
							return err
						}
						return encodeXMLValue(enc, member, depth+3)
					})
					if err != nil {
						return err
					}
				}
				return nil
			})
		default:
			return errors.New("unsupported XML-RPC result type")
		}
	})
}

func xmlRPCElement(enc *xml.Encoder, name string, content func() error) error {
	start := xml.StartElement{Name: xml.Name{Local: name}}
	if err := enc.EncodeToken(start); err != nil {
		return err
	}
	if err := content(); err != nil {
		return err
	}
	return enc.EncodeToken(start.End())
}
