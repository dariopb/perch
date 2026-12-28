package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"github.com/dariopb/perch/pkg/model"
	"go.yaml.in/yaml/v3"
)

// readConfiguration bounds input before parsing. Open with the token-file helper
// so a final-component symlink or a replacement between Lstat and open cannot
// trick the private-inline-token check. Ordinary non-secret configs may be public.
func readConfiguration(path string) ([]byte, map[string]string, error) {
	fail := func() ([]byte, map[string]string, error) {
		return nil, nil, errors.New("config: invalid configuration file")
	}
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		return fail()
	}
	f, err := openToken(path)
	if err != nil {
		return fail()
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
		return fail()
	}
	data, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil || len(data) > 1<<20 {
		return fail()
	}
	// Retain legacy JSON semantics, notably rejecting inline host tokens.
	if json.Valid(data) {
		return data, nil, nil
	}
	// Keep source-position checks unambiguous: configuration is UTF-8 only.
	// Strip an optional UTF-8 BOM before both parsing and indexing positions.
	if !utf8.Valid(data) {
		return fail()
	}
	data = bytes.TrimPrefix(data, []byte{0xef, 0xbb, 0xbf})
	if bytes.HasPrefix(data, []byte{0xef, 0xbb, 0xbf}) {
		return fail()
	}
	d := yaml.NewDecoder(bytes.NewReader(data))
	var doc yaml.Node
	if err := d.Decode(&doc); err != nil || len(doc.Content) != 1 {
		return fail()
	}
	if err := d.Decode(new(yaml.Node)); err != io.EOF {
		return fail()
	}
	// yaml.v3 discards the non-specific explicit tag "!" from Node.Style.
	// Retain source positions so that tag is rejected too, without scanning
	// quoted strings, comments or block scalar contents as YAML syntax.
	var lines [][]rune
	source := strings.NewReplacer("\r\n", "\n", "\r", "\n", "\u0085", "\n", "\u2028", "\n", "\u2029", "\n").Replace(string(data))
	for _, line := range strings.Split(source, "\n") {
		lines = append(lines, []rune(line))
	}
	value, err := yamlValue(doc.Content[0], 0, lines)
	if err != nil {
		return fail()
	}
	root, ok := value.(map[string]any)
	if !ok {
		return fail()
	}
	tokens := map[string]string{}
	hasToken := false
	if hosts, ok := root["hosts"].([]any); ok {
		for _, value := range hosts {
			row, ok := value.(map[string]any)
			if !ok {
				continue
			} // The strict host decoder rejects malformed rows.
			if value, exists := row["token"]; exists {
				hasToken = true
				token, ok := value.(string)
				if !ok {
					return fail()
				}
				id, ok := row["id"].(string)
				if !ok {
					return fail()
				}
				tokens[id] = token
				delete(row, "token")
			}
		}
	}
	// A secret-bearing document must be owned by this user and exactly 0600.
	// Check both snapshots; never include parser text, paths or values in errors.
	if hasToken && (!privateConfiguration(info) || !privateConfiguration(opened)) {
		return fail()
	}
	data, err = json.Marshal(root)
	if err != nil {
		return fail()
	}
	return data, tokens, nil
}

func privateConfiguration(info os.FileInfo) bool {
	return validTokenMode(info) && info.Mode().Perm() == 0600 && tokenOwner(info)
}

// Convert nodes explicitly instead of decoding YAML directly into Go structs:
// YAML's field matching and implicit coercions must not change the JSON schema.
func yamlValue(n *yaml.Node, depth int, lines [][]rune) (any, error) {
	invalid := errors.New("invalid YAML value")
	if depth > 64 || n.Anchor != "" || n.Kind == yaml.AliasNode || explicitYAMLTag(n, lines) {
		return nil, invalid
	}
	switch n.Kind {
	case yaml.MappingNode:
		if n.Tag != "!!map" {
			return nil, invalid
		}
		result := map[string]any{}
		for i := 0; i < len(n.Content); i += 2 {
			key := n.Content[i]
			if key.Kind != yaml.ScalarNode || key.Tag != "!!str" || key.Anchor != "" || explicitYAMLTag(key, lines) {
				return nil, invalid
			}
			if _, exists := result[key.Value]; exists {
				return nil, invalid
			}
			value, err := yamlValue(n.Content[i+1], depth+1, lines)
			if err != nil {
				return nil, err
			}
			result[key.Value] = value
		}
		return result, nil
	case yaml.SequenceNode:
		if n.Tag != "!!seq" {
			return nil, invalid
		}
		result := make([]any, 0, len(n.Content))
		for _, child := range n.Content {
			value, err := yamlValue(child, depth+1, lines)
			if err != nil {
				return nil, err
			}
			result = append(result, value)
		}
		return result, nil
	case yaml.ScalarNode:
		switch n.Tag {
		case "!!str", "!!bool", "!!int", "!!float":
			var result any
			if err := n.Decode(&result); err != nil {
				return nil, invalid
			}
			return result, nil
		}
	}
	return nil, invalid
}

func explicitYAMLTag(n *yaml.Node, lines [][]rune) bool {
	if n.Style&yaml.TaggedStyle != 0 {
		return true
	}
	line, column := n.Line-1, n.Column-1
	return line >= 0 && line < len(lines) && column >= 0 && column < len(lines[line]) && lines[line][column] == '!'
}

func decodeSettings(data []byte, dst *model.Settings) error {
	var raw map[string]json.RawMessage
	if err := decodeStrict(data, &raw); err != nil || raw == nil {
		return bad("settings")
	}
	settings := *dst
	for key, value := range raw {
		if key != "theme" {
			return bad("settings")
		}
		var theme any
		if err := decodeStrict(value, &theme); err != nil {
			return bad("settings")
		}
		s, ok := theme.(string)
		if !ok {
			return bad("settings")
		}
		switch s {
		case "system", "light", "dark":
		default:
			return bad("settings")
		}
		settings.Theme = s
	}
	*dst = settings
	return nil
}
