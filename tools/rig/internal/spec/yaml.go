package spec

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	case "true", "false", "yes", "no", "on", "off", "y", "n", "null", "~",
		".inf", "+.inf", "-.inf", ".nan", "inf", "+inf", "-inf", "nan", "...":
		return true
	}
	if _, err := strconv.ParseInt(s, 0, 64); err == nil {
		return true
	}
	if _, err := strconv.ParseFloat(s, 64); err == nil {
		return true
	}
	if s[0] == ' ' || s[len(s)-1] == ' ' || s[0] == '-' || s[0] == '+' || s[0] == '?' || s[0] == ':' ||
		s[0] == ',' || s[0] == '[' || s[0] == ']' || s[0] == '{' || s[0] == '}' ||
		s[0] == '#' || s[0] == '&' || s[0] == '*' || s[0] == '!' || s[0] == '|' ||
		s[0] == '>' || s[0] == '\'' || s[0] == '"' || s[0] == '%' || s[0] == '@' || s[0] == '`' {
		return true
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) ||
			r == 0x0085 || r == 0x2028 || r == 0x2029 ||
			r == '#' || r == '\n' || r == '\r' || r == '\t' || r == '"' || r == '\'' {
			return true
		}
	}
	if strings.Contains(s, ": ") || strings.HasSuffix(s, ":") {
		return true
	}
	return false
}

// ParseRigFile parses a strict declarative rig.yaml (or JSON) specification
// into a RunFile. Multi-document files, duplicate keys, unknown fields, and
// malformed indentation are rejected.
func ParseRigFile(data []byte) (RunFile, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return RunFile{}, fmt.Errorf("empty rig spec file")
	}
	// JSON is valid YAML 1.2.
	if trimmed[0] == '{' {
		if err := checkDuplicateJSONKeys(trimmed); err != nil {
			return RunFile{}, fmt.Errorf("parse rig JSON spec: %w", err)
		}
		rf, err := decodeStrictRunFileJSON(trimmed)
		if err != nil {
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
	rf, err := decodeStrictRunFileJSON(rawJSON)
	if err != nil {
		return RunFile{}, fmt.Errorf("decode rig spec: %w", err)
	}
	return rf, nil
}

func decodeStrictRunFileJSON(raw []byte) (RunFile, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var rf RunFile
	if err := dec.Decode(&rf); err != nil {
		return RunFile{}, err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != nil && !errors.Is(err, io.EOF) {
		return RunFile{}, fmt.Errorf("unexpected trailing content after spec document: %w", err)
	} else if err == nil {
		return RunFile{}, fmt.Errorf("multi-document JSON is not supported in rig spec")
	}
	return rf, nil
}

func checkDuplicateJSONKeys(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	return checkJSONTokenDuplicates(dec)
}

func checkJSONTokenDuplicates(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	delim, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch delim {
	case '{':
		seen := make(map[string]struct{})
		for dec.More() {
			keyTok, err := dec.Token()
			if err != nil {
				return err
			}
			key, ok := keyTok.(string)
			if !ok {
				return fmt.Errorf("expected object key string")
			}
			if _, dup := seen[key]; dup {
				return fmt.Errorf("duplicate key %q", key)
			}
			seen[key] = struct{}{}
			if err := checkJSONTokenDuplicates(dec); err != nil {
				return err
			}
		}
		_, err := dec.Token() // consume '}'
		return err
	case '[':
		for dec.More() {
			if err := checkJSONTokenDuplicates(dec); err != nil {
				return err
			}
		}
		_, err := dec.Token() // consume ']'
		return err
	}
	return nil
}

type yamlLine struct {
	indent int
	text   string
	lineNo int
}

func parseSimpleYAML(src string) (any, error) {
	rawLines := strings.Split(src, "\n")
	lines := make([]yamlLine, 0, len(rawLines))
	seenDocStart := false
	seenDocEnd := false
	for i, raw := range rawLines {
		raw = strings.TrimRight(raw, "\r")
		stripped := stripYAMLComment(raw)
		trimmed := strings.TrimSpace(stripped)
		if trimmed == "" {
			continue
		}
		if trimmed == "---" || strings.HasPrefix(trimmed, "--- ") {
			if len(lines) > 0 || seenDocStart || seenDocEnd {
				return nil, fmt.Errorf("line %d: multi-document YAML (---) is not supported", i+1)
			}
			seenDocStart = true
			if trimmed != "---" {
				return nil, fmt.Errorf("line %d: inline document content after --- is not supported", i+1)
			}
			continue
		}
		if trimmed == "..." || strings.HasPrefix(trimmed, "... ") {
			if seenDocEnd {
				return nil, fmt.Errorf("line %d: multiple YAML document end markers (...)", i+1)
			}
			seenDocEnd = true
			continue
		}
		if seenDocEnd {
			return nil, fmt.Errorf("line %d: unexpected content after YAML document end marker (...)", i+1)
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
			text:   trimmed,
			lineNo: i + 1,
		})
	}
	if len(lines) == 0 {
		return nil, fmt.Errorf("empty YAML document")
	}
	val, next, err := parseYAMLBlock(lines, 0, lines[0].indent)
	if err != nil {
		return nil, err
	}
	if next < len(lines) {
		return nil, fmt.Errorf("line %d: unexpected indentation or unread content %q", lines[next].lineNo, lines[next].text)
	}
	return val, nil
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
		if _, dup := out[key]; dup {
			return nil, idx, fmt.Errorf("line %d: duplicate key %q", ln.lineNo, key)
		}
		if rest == "" {
			idx++
			if idx < len(lines) && (lines[idx].indent > baseIndent ||
				(lines[idx].indent == baseIndent && (strings.HasPrefix(lines[idx].text, "- ") || lines[idx].text == "-"))) {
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
	if strings.HasPrefix(s, "{") {
		if !strings.HasSuffix(s, "}") {
			return nil, fmt.Errorf("line %d: unclosed flow mapping %q", lineNo, s)
		}
		return parseYAMLFlowMap(s[1:len(s)-1], lineNo)
	}
	if strings.HasPrefix(s, "[") {
		if !strings.HasSuffix(s, "]") {
			return nil, fmt.Errorf("line %d: unclosed flow sequence %q", lineNo, s)
		}
		return parseYAMLFlowSeq(s[1:len(s)-1], lineNo)
	}
	if strings.HasPrefix(s, "\"") {
		if len(s) < 2 || !strings.HasSuffix(s, "\"") {
			return nil, fmt.Errorf("line %d: unclosed double-quoted string %q", lineNo, s)
		}
		return unquoteYAMLString(s)
	}
	if strings.HasPrefix(s, "'") {
		if len(s) < 2 || !strings.HasSuffix(s, "'") {
			return nil, fmt.Errorf("line %d: unclosed single-quoted string %q", lineNo, s)
		}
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
	// Preserve octal-looking / leading-zero strings like 007 or 0755 verbatim.
	if len(s) > 1 && s[0] == '0' && s[1] >= '0' && s[1] <= '9' {
		return s, nil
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
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("line %d: duplicate key %q", lineNo, key)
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
	atTokenStart := true
	depth := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			continue
		}
		if inDouble {
			cur.WriteByte(c)
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			cur.WriteByte(c)
			if c == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
					cur.WriteByte(s[i])
				} else {
					inSingle = false
				}
			}
			continue
		}
		if atTokenStart && c == '\'' {
			inSingle = true
			atTokenStart = false
			cur.WriteByte(c)
			continue
		}
		if atTokenStart && c == '"' {
			inDouble = true
			atTokenStart = false
			cur.WriteByte(c)
			continue
		}
		switch c {
		case ' ', '\t':
			// Preserve atTokenStart across leading whitespace.
		case '[', '{':
			depth++
			atTokenStart = true
		case ']', '}':
			if depth > 0 {
				depth--
			}
			atTokenStart = false
		case ':':
			atTokenStart = true
		case ',':
			if depth == 0 {
				parts = append(parts, cur.String())
				cur.Reset()
				atTokenStart = true
				continue
			}
			atTokenStart = true
		default:
			atTokenStart = false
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
	atTokenStart := true
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble {
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				if i+1 < len(line) && line[i+1] == '\'' {
					i++
				} else {
					inSingle = false
				}
			}
			continue
		}
		if atTokenStart && c == '\'' {
			inSingle = true
			atTokenStart = false
			continue
		}
		if atTokenStart && c == '"' {
			inDouble = true
			atTokenStart = false
			continue
		}
		if c == ':' && (i+1 == len(line) || line[i+1] == ' ') {
			return strings.TrimSpace(line[:i]), strings.TrimSpace(line[i+1:]), true
		}
		if c != ' ' && c != '\t' {
			atTokenStart = false
		}
	}
	return "", "", false
}

func stripYAMLComment(line string) string {
	inSingle := false
	inDouble := false
	escaped := false
	atLineStart := true
	canStartQuote := true
	seenBlockColon := false
	flowDepth := 0
	for i := 0; i < len(line); i++ {
		c := line[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble {
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				if i+1 < len(line) && line[i+1] == '\'' {
					i++
				} else {
					inSingle = false
				}
			}
			continue
		}
		if canStartQuote && c == '\'' {
			inSingle = true
			atLineStart = false
			canStartQuote = false
			continue
		}
		if canStartQuote && c == '"' {
			inDouble = true
			atLineStart = false
			canStartQuote = false
			continue
		}
		if c == '#' && (i == 0 || line[i-1] == ' ' || line[i-1] == '\t') {
			return strings.TrimRight(line[:i], " \t")
		}
		switch c {
		case ' ', '\t':
			// Preserve atLineStart and canStartQuote across leading/separator whitespace.
		case '-':
			if atLineStart && (i+1 == len(line) || line[i+1] == ' ' || line[i+1] == '\t') {
				atLineStart = false
				canStartQuote = true
			} else {
				atLineStart = false
				canStartQuote = false
			}
		case '[', '{':
			atLineStart = false
			if canStartQuote || flowDepth > 0 {
				flowDepth++
				canStartQuote = true
			} else {
				canStartQuote = false
			}
		case ']', '}':
			atLineStart = false
			if flowDepth > 0 {
				flowDepth--
			}
			canStartQuote = false
		case ',':
			atLineStart = false
			if flowDepth > 0 {
				canStartQuote = true
			} else {
				canStartQuote = false
			}
		case ':':
			atLineStart = false
			if flowDepth > 0 {
				canStartQuote = true
			} else if !seenBlockColon && (i+1 == len(line) || line[i+1] == ' ' || line[i+1] == '\t') {
				seenBlockColon = true
				canStartQuote = true
			} else {
				canStartQuote = false
			}
		default:
			atLineStart = false
			canStartQuote = false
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
