package spec

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
)

// MarshalYAML renders a Go struct, slice, map, or primitive into clean,
// deterministic Kubernetes-idiomatic YAML using zero external dependencies.
// Struct field names follow json tags (respecting omitempty).
func MarshalYAML(v any) ([]byte, error) {
	var buf bytes.Buffer
	if err := writeYAMLValue(&buf, reflect.ValueOf(v), 0, true); err != nil {
		return nil, err
	}
	if buf.Len() > 0 && buf.Bytes()[buf.Len()-1] != '\n' {
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

func writeYAMLValue(buf *bytes.Buffer, v reflect.Value, indent int, topLevel bool) error {
	for v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
		if v.IsNil() {
			buf.WriteString("null")
			return nil
		}
		v = v.Elem()
	}

	switch v.Kind() {
	case reflect.String:
		buf.WriteString(formatYAMLScalarString(v.String()))
		return nil
	case reflect.Bool:
		if v.Bool() {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
		return nil
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		buf.WriteString(strconv.FormatInt(v.Int(), 10))
		return nil
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		buf.WriteString(strconv.FormatUint(v.Uint(), 10))
		return nil
	case reflect.Float32, reflect.Float64:
		buf.WriteString(strconv.FormatFloat(v.Float(), 'f', -1, 64))
		return nil
	case reflect.Struct:
		return writeYAMLStruct(buf, v, indent, topLevel)
	case reflect.Map:
		return writeYAMLMap(buf, v, indent, topLevel)
	case reflect.Slice, reflect.Array:
		return writeYAMLSlice(buf, v, indent, topLevel)
	default:
		return fmt.Errorf("unsupported YAML kind %s", v.Kind())
	}
}

type structFieldEntry struct {
	name string
	val  reflect.Value
}

func collectStructFields(v reflect.Value) []structFieldEntry {
	t := v.Type()
	var fields []structFieldEntry
	for i := 0; i < t.NumField(); i++ {
		sf := t.Field(i)
		if !sf.IsExported() {
			continue
		}
		tag := sf.Tag.Get("json")
		if tag == "-" {
			continue
		}
		parts := strings.Split(tag, ",")
		name := parts[0]
		if name == "" {
			name = sf.Name
		}
		omitEmpty := false
		for _, opt := range parts[1:] {
			if opt == "omitempty" {
				omitEmpty = true
			}
		}
		fv := v.Field(i)
		if sf.Anonymous && tag == "" && fv.Kind() == reflect.Struct {
			fields = append(fields, collectStructFields(fv)...)
			continue
		}
		if omitEmpty && isZeroValue(fv) {
			continue
		}
		fields = append(fields, structFieldEntry{name: name, val: fv})
	}
	return fields
}

func writeYAMLStruct(buf *bytes.Buffer, v reflect.Value, indent int, topLevel bool) error {
	fields := collectStructFields(v)
	if len(fields) == 0 {
		buf.WriteString("{}")
		return nil
	}
	prefix := strings.Repeat(" ", indent)
	for i, f := range fields {
		if i > 0 || !topLevel {
			buf.WriteString(prefix)
		}
		buf.WriteString(formatYAMLKey(f.name))
		buf.WriteByte(':')
		if isCompositeValue(f.val) {
			if isEmptyComposite(f.val) {
				buf.WriteByte(' ')
				if err := writeYAMLValue(buf, f.val, indent+2, false); err != nil {
					return err
				}
				buf.WriteByte('\n')
			} else {
				buf.WriteByte('\n')
				if err := writeYAMLValue(buf, f.val, indent+2, false); err != nil {
					return err
				}
			}
		} else {
			buf.WriteByte(' ')
			if err := writeYAMLValue(buf, f.val, indent+2, false); err != nil {
				return err
			}
			buf.WriteByte('\n')
		}
	}
	return nil
}

func writeYAMLMap(buf *bytes.Buffer, v reflect.Value, indent int, topLevel bool) error {
	if v.Len() == 0 {
		buf.WriteString("{}")
		return nil
	}
	keys := make([]string, 0, v.Len())
	keyVals := make(map[string]reflect.Value, v.Len())
	iter := v.MapRange()
	for iter.Next() {
		k := fmt.Sprint(iter.Key().Interface())
		keys = append(keys, k)
		keyVals[k] = iter.Value()
	}
	sort.Strings(keys)

	prefix := strings.Repeat(" ", indent)
	for i, k := range keys {
		val := keyVals[k]
		if i > 0 || !topLevel {
			buf.WriteString(prefix)
		}
		buf.WriteString(formatYAMLKey(k))
		buf.WriteByte(':')
		if isCompositeValue(val) {
			if isEmptyComposite(val) {
				buf.WriteByte(' ')
				if err := writeYAMLValue(buf, val, indent+2, false); err != nil {
					return err
				}
				buf.WriteByte('\n')
			} else {
				buf.WriteByte('\n')
				if err := writeYAMLValue(buf, val, indent+2, false); err != nil {
					return err
				}
			}
		} else {
			buf.WriteByte(' ')
			if err := writeYAMLValue(buf, val, indent+2, false); err != nil {
				return err
			}
			buf.WriteByte('\n')
		}
	}
	return nil
}

func writeYAMLSlice(buf *bytes.Buffer, v reflect.Value, indent int, _ bool) error {
	if v.Len() == 0 {
		buf.WriteString("[]")
		return nil
	}
	prefix := strings.Repeat(" ", indent)
	for i := 0; i < v.Len(); i++ {
		elem := v.Index(i)
		buf.WriteString(prefix)
		buf.WriteString("- ")
		if isCompositeValue(elem) && !isEmptyComposite(elem) {
			// Render first line inline after "- " for structs and maps.
			unwrapped := elem
			for unwrapped.Kind() == reflect.Pointer || unwrapped.Kind() == reflect.Interface {
				unwrapped = unwrapped.Elem()
			}
			if unwrapped.Kind() == reflect.Struct || unwrapped.Kind() == reflect.Map {
				if err := writeYAMLValue(buf, unwrapped, indent+2, true); err != nil {
					return err
				}
			} else {
				buf.WriteByte('\n')
				if err := writeYAMLValue(buf, unwrapped, indent+2, false); err != nil {
					return err
				}
			}
		} else {
			if err := writeYAMLValue(buf, elem, indent+2, false); err != nil {
				return err
			}
			buf.WriteByte('\n')
		}
	}
	return nil
}

func isCompositeValue(v reflect.Value) bool {
	for v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
		if v.IsNil() {
			return false
		}
		v = v.Elem()
	}
	switch v.Kind() {
	case reflect.Struct, reflect.Map, reflect.Slice, reflect.Array:
		return true
	default:
		return false
	}
}

func isEmptyComposite(v reflect.Value) bool {
	for v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
		if v.IsNil() {
			return true
		}
		v = v.Elem()
	}
	switch v.Kind() {
	case reflect.Struct:
		return len(collectStructFields(v)) == 0
	case reflect.Map, reflect.Slice, reflect.Array:
		return v.Len() == 0
	default:
		return false
	}
}

func isZeroValue(v reflect.Value) bool {
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		return v.IsNil()
	case reflect.Slice, reflect.Map:
		return v.IsNil() || v.Len() == 0
	case reflect.String:
		return v.Len() == 0
	case reflect.Bool:
		return !v.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return v.Int() == 0
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return v.Uint() == 0
	case reflect.Float32, reflect.Float64:
		return v.Float() == 0
	case reflect.Struct:
		return v.IsZero()
	default:
		return false
	}
}

func formatYAMLKey(k string) string {
	if needsYAMLQuoting(k) {
		return strconv.Quote(k)
	}
	return k
}

func formatYAMLScalarString(s string) string {
	if needsYAMLQuoting(s) {
		return strconv.Quote(s)
	}
	return s
}

func needsYAMLQuoting(s string) bool {
	if s == "" {
		return true
	}
	lower := strings.ToLower(s)
	switch lower {
	case "true", "false", "yes", "no", "on", "off", "y", "n", "null", "~":
		return true
	}
	if _, err := strconv.ParseInt(s, 0, 64); err == nil {
		return true
	}
	if _, err := strconv.ParseFloat(s, 64); err == nil {
		return true
	}
	if s[0] == ' ' || s[len(s)-1] == ' ' || s[0] == '-' || s[0] == '?' || s[0] == ':' ||
		s[0] == ',' || s[0] == '[' || s[0] == ']' || s[0] == '{' || s[0] == '}' ||
		s[0] == '#' || s[0] == '&' || s[0] == '*' || s[0] == '!' || s[0] == '|' ||
		s[0] == '>' || s[0] == '\'' || s[0] == '"' || s[0] == '%' || s[0] == '@' || s[0] == '`' {
		return true
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == '#' || r == '\n' || r == '\r' || r == '\t' || r == '"' || r == '\'' {
			return true
		}
	}
	if strings.Contains(s, ": ") || strings.HasSuffix(s, ":") {
		return true
	}
	return false
}

// ParseRigFile parses a declarative rig.yaml (or JSON) specification into a RunFile.
func ParseRigFile(data []byte) (RunFile, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return RunFile{}, fmt.Errorf("empty rig spec file")
	}
	// JSON is valid YAML 1.2.
	if trimmed[0] == '{' {
		var rf RunFile
		if err := json.Unmarshal(trimmed, &rf); err != nil {
			return RunFile{}, fmt.Errorf("parse rig JSON spec: %w", err)
		}
		return rf, nil
	}

	root, err := parseSimpleYAML(string(data))
	if err != nil {
		return RunFile{}, fmt.Errorf("parse rig YAML spec: %w", err)
	}
	m, ok := root.(map[string]any)
	if !ok {
		return RunFile{}, fmt.Errorf("rig spec root must be a YAML mapping")
	}
	rawJSON, err := json.Marshal(m)
	if err != nil {
		return RunFile{}, fmt.Errorf("normalize rig spec: %w", err)
	}
	var rf RunFile
	if err := json.Unmarshal(rawJSON, &rf); err != nil {
		return RunFile{}, fmt.Errorf("decode rig spec: %w", err)
	}
	return rf, nil
}

type yamlLine struct {
	indent int
	text   string
	lineNo int
}

func parseSimpleYAML(src string) (any, error) {
	rawLines := strings.Split(src, "\n")
	lines := make([]yamlLine, 0, len(rawLines))
	for i, raw := range rawLines {
		raw = strings.TrimRight(raw, "\r")
		stripped := stripYAMLComment(raw)
		if strings.TrimSpace(stripped) == "" || strings.TrimSpace(stripped) == "---" || strings.TrimSpace(stripped) == "..." {
			continue
		}
		indent := 0
		for indent < len(stripped) && stripped[indent] == ' ' {
			indent++
		}
		if indent < len(stripped) && stripped[indent] == '\t' {
			return nil, fmt.Errorf("line %d: tabs are not allowed for indentation in YAML", i+1)
		}
		lines = append(lines, yamlLine{
			indent: indent,
			text:   strings.TrimSpace(stripped),
			lineNo: i + 1,
		})
	}
	if len(lines) == 0 {
		return map[string]any{}, nil
	}
	val, _, err := parseYAMLBlock(lines, 0, lines[0].indent)
	return val, err
}

func parseYAMLBlock(lines []yamlLine, idx int, baseIndent int) (any, int, error) {
	if idx >= len(lines) {
		return nil, idx, nil
	}
	if strings.HasPrefix(lines[idx].text, "- ") || lines[idx].text == "-" {
		return parseYAMLSeq(lines, idx, baseIndent)
	}
	return parseYAMLMap(lines, idx, baseIndent)
}

func parseYAMLSeq(lines []yamlLine, idx int, baseIndent int) ([]any, int, error) {
	out := make([]any, 0)
	for idx < len(lines) {
		ln := lines[idx]
		if ln.indent < baseIndent {
			break
		}
		if ln.indent > baseIndent {
			return nil, idx, fmt.Errorf("line %d: unexpected indentation in sequence", ln.lineNo)
		}
		if !strings.HasPrefix(ln.text, "- ") && ln.text != "-" {
			break
		}
		rest := strings.TrimSpace(strings.TrimPrefix(ln.text, "-"))
		if rest == "" {
			idx++
			if idx < len(lines) && lines[idx].indent > baseIndent {
				child, next, err := parseYAMLBlock(lines, idx, lines[idx].indent)
				if err != nil {
					return nil, idx, err
				}
				out = append(out, child)
				idx = next
			} else {
				out = append(out, nil)
			}
			continue
		}
		val, err := parseYAMLScalarOrFlow(rest, ln.lineNo)
		if err != nil {
			return nil, idx, err
		}
		out = append(out, val)
		idx++
	}
	return out, idx, nil
}

func parseYAMLMap(lines []yamlLine, idx int, baseIndent int) (map[string]any, int, error) {
	out := make(map[string]any)
	for idx < len(lines) {
		ln := lines[idx]
		if ln.indent < baseIndent {
			break
		}
		if ln.indent > baseIndent {
			return nil, idx, fmt.Errorf("line %d: unexpected indentation in mapping", ln.lineNo)
		}
		k, rest, ok := splitYAMLKeyValue(ln.text)
		if !ok {
			return nil, idx, fmt.Errorf("line %d: expected key: value, got %q", ln.lineNo, ln.text)
		}
		key, err := unquoteYAMLString(k)
		if err != nil {
			return nil, idx, fmt.Errorf("line %d: invalid key %q: %w", ln.lineNo, k, err)
		}
		if rest == "" {
			idx++
			if idx < len(lines) && lines[idx].indent > baseIndent {
				child, next, err := parseYAMLBlock(lines, idx, lines[idx].indent)
				if err != nil {
					return nil, idx, err
				}
				out[key] = child
				idx = next
			} else {
				out[key] = nil
			}
			continue
		}
		val, err := parseYAMLScalarOrFlow(rest, ln.lineNo)
		if err != nil {
			return nil, idx, err
		}
		out[key] = val
		idx++
	}
	return out, idx, nil
}

func parseYAMLScalarOrFlow(raw string, lineNo int) (any, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	if strings.HasPrefix(s, "{") && strings.HasSuffix(s, "}") {
		return parseYAMLFlowMap(s[1:len(s)-1], lineNo)
	}
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		return parseYAMLFlowSeq(s[1:len(s)-1], lineNo)
	}
	if (strings.HasPrefix(s, "\"") && strings.HasSuffix(s, "\"")) ||
		(strings.HasPrefix(s, "'") && strings.HasSuffix(s, "'")) {
		return unquoteYAMLString(s)
	}
	switch s {
	case "true", "True", "TRUE":
		return true, nil
	case "false", "False", "FALSE":
		return false, nil
	case "null", "Null", "NULL", "~":
		return nil, nil
	}
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		return i, nil
	}
	return s, nil
}

func parseYAMLFlowMap(inner string, lineNo int) (map[string]any, error) {
	out := make(map[string]any)
	items := splitTopLevelCommas(inner)
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		k, v, ok := splitYAMLKeyValue(item)
		if !ok {
			return nil, fmt.Errorf("line %d: invalid flow map entry %q", lineNo, item)
		}
		key, err := unquoteYAMLString(k)
		if err != nil {
			return nil, fmt.Errorf("line %d: invalid flow map key %q: %w", lineNo, k, err)
		}
		val, err := parseYAMLScalarOrFlow(v, lineNo)
		if err != nil {
			return nil, err
		}
		out[key] = val
	}
	return out, nil
}

func parseYAMLFlowSeq(inner string, lineNo int) ([]any, error) {
	out := make([]any, 0)
	items := splitTopLevelCommas(inner)
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		val, err := parseYAMLScalarOrFlow(item, lineNo)
		if err != nil {
			return nil, err
		}
		out = append(out, val)
	}
	return out, nil
}

func splitTopLevelCommas(s string) []string {
	var parts []string
	var cur strings.Builder
	inSingle := false
	inDouble := false
	escaped := false
	depth := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			continue
		}
		if c == '\\' && inDouble {
			cur.WriteByte(c)
			escaped = true
			continue
		}
		if c == '\'' && !inDouble {
			inSingle = !inSingle
			cur.WriteByte(c)
			continue
		}
		if c == '"' && !inSingle {
			inDouble = !inDouble
			cur.WriteByte(c)
			continue
		}
		if !inSingle && !inDouble {
			switch c {
			case '[', '{':
				depth++
			case ']', '}':
				if depth > 0 {
					depth--
				}
			case ',':
				if depth == 0 {
					parts = append(parts, cur.String())
					cur.Reset()
					continue
				}
			}
		}
		cur.WriteByte(c)
	}
	if cur.Len() > 0 {
		parts = append(parts, cur.String())
	}
	return parts
}

func splitYAMLKeyValue(line string) (string, string, bool) {
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' && inDouble {
			escaped = true
			continue
		}
		if c == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if c == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if !inSingle && !inDouble && c == ':' {
			if i+1 == len(line) || line[i+1] == ' ' {
				return strings.TrimSpace(line[:i]), strings.TrimSpace(line[i+1:]), true
			}
		}
	}
	return "", "", false
}

func stripYAMLComment(line string) string {
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if c == '\\' && inDouble {
			escaped = true
			continue
		}
		if c == '\'' && !inDouble {
			inSingle = !inSingle
			continue
		}
		if c == '"' && !inSingle {
			inDouble = !inDouble
			continue
		}
		if !inSingle && !inDouble && c == '#' && (i == 0 || line[i-1] == ' ' || line[i-1] == '\t') {
			return strings.TrimRight(line[:i], " \t")
		}
	}
	return line
}

func unquoteYAMLString(s string) (string, error) {
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' {
		return strconv.Unquote(s)
	}
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		return strings.ReplaceAll(s[1:len(s)-1], "''", "'"), nil
	}
	return s, nil
}
