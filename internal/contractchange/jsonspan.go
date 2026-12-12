package contractchange

import (
	"encoding/json"
	"fmt"
)

// jsonNode is a parsed JSON value that remembers its exact byte span, so a
// migration can splice one token without reformatting the rest of the file.
type jsonNode struct {
	Kind    byte // 'o' object, 'a' array, 's' string, 'n' number, 'l' literal
	Start   int
	End     int // exclusive
	Members []jsonMember
	Items   []*jsonNode
}

type jsonMember struct {
	Key   string
	Value *jsonNode
}

// member returns the value under key; duplicate keys are rejected at parse
// time, so the answer is never ambiguous.
func (n *jsonNode) member(key string) *jsonNode {
	if n == nil || n.Kind != 'o' {
		return nil
	}
	for _, m := range n.Members {
		if m.Key == key {
			return m.Value
		}
	}
	return nil
}

// parseJSONSpans parses a complete JSON document. It rejects invalid JSON,
// trailing data and duplicate object keys.
func parseJSONSpans(data []byte) (*jsonNode, error) {
	if !json.Valid(data) {
		return nil, fmt.Errorf("invalid JSON")
	}
	p := &jsonSpanParser{data: data}
	node, err := p.value()
	if err != nil {
		return nil, err
	}
	p.skipSpace()
	if p.pos != len(p.data) {
		return nil, fmt.Errorf("trailing data at byte %d", p.pos)
	}
	return node, nil
}

type jsonSpanParser struct {
	data []byte
	pos  int
}

func (p *jsonSpanParser) skipSpace() {
	for p.pos < len(p.data) {
		switch p.data[p.pos] {
		case ' ', '\t', '\n', '\r':
			p.pos++
		default:
			return
		}
	}
}

// value assumes json.Valid already accepted the document, so it only tracks
// positions and structure.
func (p *jsonSpanParser) value() (*jsonNode, error) {
	p.skipSpace()
	if p.pos >= len(p.data) {
		return nil, fmt.Errorf("unexpected end of JSON")
	}
	start := p.pos
	switch p.data[p.pos] {
	case '{':
		node := &jsonNode{Kind: 'o', Start: start}
		p.pos++
		seen := map[string]bool{}
		for {
			p.skipSpace()
			if p.data[p.pos] == '}' {
				p.pos++
				break
			}
			if p.data[p.pos] == ',' {
				p.pos++
				p.skipSpace()
			}
			keyNode := p.stringToken()
			var key string
			if err := json.Unmarshal(p.data[keyNode.Start:keyNode.End], &key); err != nil {
				return nil, err
			}
			if seen[key] {
				return nil, fmt.Errorf("duplicate object key %q at byte %d", key, keyNode.Start)
			}
			seen[key] = true
			p.skipSpace()
			p.pos++ // ':'
			child, err := p.value()
			if err != nil {
				return nil, err
			}
			node.Members = append(node.Members, jsonMember{Key: key, Value: child})
		}
		node.End = p.pos
		return node, nil
	case '[':
		node := &jsonNode{Kind: 'a', Start: start}
		p.pos++
		for {
			p.skipSpace()
			if p.data[p.pos] == ']' {
				p.pos++
				break
			}
			if p.data[p.pos] == ',' {
				p.pos++
			}
			child, err := p.value()
			if err != nil {
				return nil, err
			}
			node.Items = append(node.Items, child)
		}
		node.End = p.pos
		return node, nil
	case '"':
		return p.stringToken(), nil
	case 't', 'f', 'n':
		for p.pos < len(p.data) && p.data[p.pos] >= 'a' && p.data[p.pos] <= 'z' {
			p.pos++
		}
		return &jsonNode{Kind: 'l', Start: start, End: p.pos}, nil
	default:
		for p.pos < len(p.data) && isJSONNumberByte(p.data[p.pos]) {
			p.pos++
		}
		return &jsonNode{Kind: 'n', Start: start, End: p.pos}, nil
	}
}

func isJSONNumberByte(c byte) bool {
	return (c >= '0' && c <= '9') || c == '-' || c == '+' || c == '.' || c == 'e' || c == 'E'
}

func (p *jsonSpanParser) stringToken() *jsonNode {
	start := p.pos
	p.pos++ // opening quote
	for p.data[p.pos] != '"' {
		if p.data[p.pos] == '\\' {
			p.pos++
		}
		p.pos++
	}
	p.pos++
	return &jsonNode{Kind: 's', Start: start, End: p.pos}
}
