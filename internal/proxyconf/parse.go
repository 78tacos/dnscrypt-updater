package proxyconf

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

func parseExampleTOML(src string, types map[string]string) (Catalog, error) {
	lines := splitKeepNL(src)
	cat := Catalog{Sections: nil, Fields: nil}

	section := ""
	sectionTitle := "Global settings"
	sectionHelp := ""
	help := make([]string, 0, 8)
	seenSection := map[string]string{}

	ensureSection := func() {
		id := section
		title := sectionTitle
		if id != "" && title == "Global settings" {
			title = prettySection(id)
		}
		if prev, ok := seenSection[id]; ok && prev == title {
			return
		}
		if _, ok := seenSection[id]; !ok {
			cat.Sections = append(cat.Sections, Section{ID: id, Title: title, Help: strings.TrimSpace(sectionHelp)})
			seenSection[id] = title
		}
	}

	i := 0
	for i < len(lines) {
		raw := lines[i]
		trim := strings.TrimSpace(stripNL(raw))

		if title, ok := bannerTitle(trim); ok {
			sectionTitle = title
			sectionHelp = ""
			help = help[:0]
			i++
			continue
		}
		if isDecorHash(trim) {
			help = help[:0]
			i++
			continue
		}

		if t, commented, ok := tableHeader(trim); ok {
			if !commented {
				section = t
				ensureSection()
				help = help[:0]
			}
			i++
			continue
		}

		if strings.HasPrefix(trim, "##") {
			text := strings.TrimSpace(strings.TrimPrefix(trim, "##"))
			help = append(help, text)
			i++
			continue
		}
		if isHelpComment(trim) {
			text := strings.TrimSpace(strings.TrimPrefix(trim, "#"))
			help = append(help, text)
			i++
			continue
		}

		key, val, commented, end, incomplete, ok := readKey(lines, i)
		if incomplete {
			return Catalog{}, fmt.Errorf("example toml: incomplete value for %q", key)
		}
		if !ok {
			if trim != "" && !hashOnlyLine(trim) {
				return Catalog{}, fmt.Errorf("example toml: cannot parse %q", trim)
			}
			i++
			continue
		}
		ensureSection()
		path := fieldPath(section, key)
		helpText := strings.TrimSpace(strings.Join(nonEmpty(help), "\n"))
		f := Field{
			Path:         path,
			Key:          key,
			Section:      section,
			SectionTitle: sectionTitleFor(section, sectionTitle, seenSection),
			Type:         inferType(path, val, types),
			Help:         helpText,
			DefaultRaw:   strings.TrimSpace(val),
			Commented:    commented,
			Examples:     extractExamples(helpText, val),
			Warning:      hasWarning(helpText),
		}
		if !commented {
			if d, err := decodeTOMLScalar(val, f.Type); err == nil {
				f.Default = d
			}
		} else if d, err := decodeTOMLScalar(val, f.Type); err == nil {
			f.Default = d
		}
		cat.Fields = append(cat.Fields, f)
		help = help[:0]
		i = end + 1
	}

	rel := relatedByPath()
	easy := make(map[string]bool, len(easyPaths))
	for _, p := range easyPaths {
		easy[p] = true
	}
	for i := range cat.Fields {
		if pair, ok := rel[cat.Fields[i].Path]; ok {
			cat.Fields[i].RelatedFile = pair[0]
			cat.Fields[i].ExampleFile = pair[1]
		}
		cat.Fields[i].Easy = easy[cat.Fields[i].Path]
	}
	cat.CompanionFiles = companionLiveNames()
	if len(cat.Fields) == 0 {
		return cat, fmt.Errorf("example toml contained no settings")
	}
	return cat, nil
}

func sectionTitleFor(id, current string, seen map[string]string) string {
	if t, ok := seen[id]; ok && t != "" {
		return t
	}
	if id == "" {
		return "Global settings"
	}
	if current != "" {
		return current
	}
	return prettySection(id)
}

func prettySection(id string) string {
	if id == "" {
		return "Global settings"
	}
	parts := strings.Split(id, ".")
	for i, p := range parts {
		p = strings.ReplaceAll(p, "_", " ")
		if p == "" {
			continue
		}
		parts[i] = strings.ToUpper(p[:1]) + p[1:]
	}
	return strings.Join(parts, " / ")
}

func bannerTitle(trim string) (string, bool) {
	if !strings.HasPrefix(trim, "#") {
		return "", false
	}
	inner := strings.Trim(strings.TrimSpace(strings.TrimPrefix(trim, "#")), "#")
	inner = strings.TrimSpace(inner)
	if inner == "" || strings.Contains(inner, "dnscrypt-proxy configuration") {
		return "", false
	}
	if len(trim) < 10 || !strings.Contains(trim, "  ") {
		// require the padded banner style: "#    Title    #"
		if !(strings.HasPrefix(trim, "#  ") && strings.HasSuffix(trim, "  #")) && !strings.Contains(trim, "     ") {
			return "", false
		}
	}
	if strings.ContainsAny(inner, "=[]") {
		return "", false
	}
	if len(inner) < 3 || len(inner) > 60 {
		return "", false
	}
	return inner, true
}

// hashOnlyLine is a banner rule made of '#' and spaces, including the short
// rules in the boxed title that are not long enough to be section decorations.
func hashOnlyLine(trim string) bool {
	s := strings.ReplaceAll(trim, " ", "")
	if s == "" {
		return false
	}
	for _, r := range s {
		if r != '#' {
			return false
		}
	}
	return true
}

func isDecorHash(trim string) bool {
	s := strings.ReplaceAll(trim, " ", "")
	if len(s) < 8 {
		return false
	}
	for _, r := range s {
		if r != '#' {
			return false
		}
	}
	return true
}

func isHelpComment(trim string) bool {
	if !strings.HasPrefix(trim, "#") || strings.HasPrefix(trim, "##") {
		return false
	}
	if _, ok := bannerTitle(trim); ok {
		return false
	}
	if strings.Trim(trim, "# ") == "" {
		return false
	}
	if _, _, ok := tableHeader(trim); ok {
		return false
	}
	body := strings.TrimSpace(strings.TrimPrefix(trim, "#"))
	if eq := strings.Index(body, "="); eq > 0 {
		key := strings.TrimSpace(body[:eq])
		if key != "" && !strings.ContainsAny(key, " \t[]") {
			ok := true
			for _, r := range key {
				if !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-') {
					ok = false
					break
				}
			}
			if ok {
				return false // commented-out assignment
			}
		}
	}
	return true
}

func tableHeader(trim string) (name string, commented bool, ok bool) {
	s := strings.TrimSpace(trim)
	if strings.HasPrefix(s, "#") {
		commented = true
		s = strings.TrimSpace(strings.TrimPrefix(s, "#"))
	}
	s = strings.TrimSpace(stripInlineComment(s))
	if strings.HasPrefix(s, "[[") && strings.HasSuffix(s, "]]") && len(s) >= 4 {
		name = strings.TrimSpace(s[2 : len(s)-2])
	} else if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") && len(s) >= 2 {
		name = strings.TrimSpace(s[1 : len(s)-1])
	} else {
		return "", false, false
	}
	if !isValidTableName(name) {
		return "", false, false
	}
	return name, commented, true
}

func isValidTableName(name string) bool {
	if name == "" {
		return false
	}
	inSQ, inDQ := false, false
	for i := 0; i < len(name); i++ {
		c := name[i]
		if inDQ {
			if c == '\\' {
				if i+1 >= len(name) {
					return false
				}
				i++
				continue
			}
			if c == '"' {
				inDQ = false
			}
			continue
		}
		if inSQ {
			if c == '\'' {
				inSQ = false
			}
			continue
		}
		switch c {
		case '\'':
			inSQ = true
		case '"':
			inDQ = true
		default:
			if !(c == '.' || c == '_' || c == '-' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
				return false
			}
		}
	}
	return !inSQ && !inDQ
}

func readKey(lines []string, i int) (key, val string, commented bool, end int, incomplete, ok bool) {
	trim := strings.TrimSpace(stripNL(lines[i]))
	if trim == "" || strings.HasPrefix(trim, "##") {
		return "", "", false, i, false, false
	}
	line := trim
	if strings.HasPrefix(line, "#") {
		commented = true
		line = strings.TrimSpace(strings.TrimPrefix(line, "#"))
	}
	eq := strings.Index(line, "=")
	if eq <= 0 {
		return "", "", false, i, false, false
	}
	key = strings.TrimSpace(line[:eq])
	if key == "" || strings.ContainsAny(key, " \t[]") {
		return "", "", false, i, false, false
	}
	for _, r := range key {
		if !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' || r == '-') {
			return "", "", false, i, false, false
		}
	}
	rest := strings.TrimSpace(line[eq+1:])
	val, end, incomplete = readValue(lines, i, rest, commented)
	if end < i {
		return "", "", false, i, false, false
	}
	return key, val, commented, end, incomplete, true
}

func readValue(lines []string, start int, rest string, commented bool) (val string, end int, incomplete bool) {
	rest = stripInlineComment(rest)
	open := countOpen(rest)
	if open == 0 {
		return strings.TrimSpace(rest), start, false
	}
	var b strings.Builder
	b.WriteString(strings.TrimSpace(rest))
	end = start
	for j := start + 1; j < len(lines) && open > 0; j++ {
		t := strings.TrimSpace(stripNL(lines[j]))
		if commented {
			if !strings.HasPrefix(t, "#") {
				break
			}
			t = strings.TrimSpace(strings.TrimPrefix(t, "#"))
		}
		t = stripInlineComment(t)
		b.WriteByte(' ')
		b.WriteString(t)
		open += countOpen(t)
		end = j
	}
	return strings.TrimSpace(b.String()), end, open != 0
}

func countOpen(s string) int {
	inSQ, inDQ := false, false
	n := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inDQ {
			if c == '\\' {
				i++
				continue
			}
			if c == '"' {
				inDQ = false
			}
			continue
		}
		if inSQ {
			if c == '\'' {
				inSQ = false
			}
			continue
		}
		switch c {
		case '\'':
			inSQ = true
		case '"':
			inDQ = true
		case '[', '{':
			n++
		case ']', '}':
			n--
		}
	}
	return n
}

func stripInlineComment(s string) string {
	inSQ, inDQ := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inDQ {
			if c == '\\' {
				i++
				continue
			}
			if c == '"' {
				inDQ = false
			}
			continue
		}
		if inSQ {
			if c == '\'' {
				inSQ = false
			}
			continue
		}
		switch c {
		case '\'':
			inSQ = true
		case '"':
			inDQ = true
		case '#':
			return strings.TrimSpace(s[:i])
		}
	}
	return s
}

func inferType(path, raw string, types map[string]string) string {
	// Vendored config.go wins. Keys it does not describe are inferred from the example value.
	if t := lookupType(types, path); t != "" && t != TypeTable && t != TypeTableMap && t != TypeUnknown {
		return t
	}
	return inferTypeFromExample(raw)
}

// inferTypeFromExample maps an example value to a UI type hint.
// bool, int, float, string, array (string_list / int_list / inline_table_list), or table.
// Anything else is a string.
func inferTypeFromExample(raw string) string {
	s := strings.TrimSpace(raw)
	switch s {
	case "true", "false":
		return TypeBool
	}
	if s == "" {
		return TypeString
	}
	if strings.HasPrefix(s, "[") {
		return inferArrayType(s)
	}
	if strings.HasPrefix(s, "{") {
		return TypeTable
	}
	if strings.HasPrefix(s, "\"") || strings.HasPrefix(s, "'") {
		return TypeString
	}
	if _, err := strconv.ParseInt(s, 10, 64); err == nil {
		return TypeInt
	}
	if strings.ContainsAny(s, ".eE") {
		if _, err := strconv.ParseFloat(s, 64); err == nil {
			return TypeFloat
		}
	}
	return TypeString
}

func inferArrayType(s string) string {
	if strings.Contains(s, "{") {
		return TypeInlineTableList
	}
	inner := strings.TrimSpace(s)
	if strings.HasPrefix(inner, "[") {
		inner = strings.TrimSpace(inner[1:])
	}
	if strings.HasSuffix(inner, "]") {
		inner = strings.TrimSpace(inner[:len(inner)-1])
	}
	if strings.TrimSpace(inner) == "" {
		return TypeStringList
	}
	allInt := false
	for _, p := range splitTOMLList(inner) {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		allInt = true
		if _, err := strconv.ParseInt(p, 10, 64); err != nil {
			return TypeStringList
		}
	}
	if allInt {
		return TypeIntList
	}
	return TypeStringList
}

func decodeTOMLScalar(raw, typ string) (any, error) {
	s := strings.TrimSpace(raw)
	switch typ {
	case TypeBool:
		return strconv.ParseBool(s)
	case TypeInt:
		return strconv.ParseInt(s, 10, 64)
	case TypeFloat:
		return strconv.ParseFloat(s, 64)
	case TypeString:
		return unquoteTOML(s), nil
	case TypeStringList:
		return parseStringList(s), nil
	case TypeIntList:
		return parseIntList(s), nil
	default:
		if s == "" {
			return nil, strconv.ErrSyntax
		}
		var v any
		if err := json.Unmarshal([]byte(tomlishToJSON(s)), &v); err == nil {
			return v, nil
		}
		return s, nil
	}
}

func unquoteTOML(s string) string {
	s = strings.TrimSpace(s)
	if len(s) >= 6 {
		if strings.HasPrefix(s, "'''") && strings.HasSuffix(s, "'''") {
			inner := s[3 : len(s)-3]
			inner = strings.TrimPrefix(inner, "\r\n")
			inner = strings.TrimPrefix(inner, "\n")
			return inner
		}
		if strings.HasPrefix(s, `"""`) && strings.HasSuffix(s, `"""`) {
			inner := s[3 : len(s)-3]
			inner = strings.TrimPrefix(inner, "\r\n")
			inner = strings.TrimPrefix(inner, "\n")
			if u, ok := unescapeTOMLBasic(inner); ok {
				return u
			}
			return inner
		}
	}
	if len(s) >= 2 {
		if s[0] == '\'' && s[len(s)-1] == '\'' {
			return s[1 : len(s)-1]
		}
		if s[0] == '"' && s[len(s)-1] == '"' {
			inner := s[1 : len(s)-1]
			if u, ok := unescapeTOMLBasic(inner); ok {
				return u
			}
			return inner
		}
	}
	return s
}

func unescapeTOMLBasic(s string) (string, bool) {
	if !strings.ContainsRune(s, '\\') {
		return s, true
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' {
			b.WriteByte(s[i])
			continue
		}
		if i+1 >= len(s) {
			return "", false
		}
		i++
		switch s[i] {
		case 'b':
			b.WriteByte('\b')
		case 't':
			b.WriteByte('\t')
		case 'n':
			b.WriteByte('\n')
		case 'f':
			b.WriteByte('\f')
		case 'r':
			b.WriteByte('\r')
		case 'e':
			b.WriteByte(0x1b)
		case '"':
			b.WriteByte('"')
		case '\\':
			b.WriteByte('\\')
		case 'u':
			if i+4 >= len(s) {
				return "", false
			}
			v, err := strconv.ParseUint(s[i+1:i+5], 16, 32)
			if err != nil || !utf8.ValidRune(rune(v)) {
				return "", false
			}
			b.WriteRune(rune(v))
			i += 4
		case 'U':
			if i+8 >= len(s) {
				return "", false
			}
			v, err := strconv.ParseUint(s[i+1:i+9], 16, 32)
			if err != nil || !utf8.ValidRune(rune(v)) {
				return "", false
			}
			b.WriteRune(rune(v))
			i += 8
		default:
			return "", false
		}
	}
	return b.String(), true
}

func parseStringList(s string) []string {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "[")
	s = strings.TrimSuffix(s, "]")
	if strings.TrimSpace(s) == "" {
		return []string{}
	}
	parts := splitTOMLList(s)
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		out = append(out, unquoteTOML(p))
	}
	return out
}

func parseIntList(s string) []int64 {
	s = strings.TrimSpace(s)
	s = strings.TrimPrefix(s, "[")
	s = strings.TrimSuffix(s, "]")
	parts := splitTOMLList(s)
	out := make([]int64, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		n, err := strconv.ParseInt(p, 10, 64)
		if err != nil {
			continue
		}
		out = append(out, n)
	}
	return out
}

func splitTOMLList(s string) []string {
	var parts []string
	var b strings.Builder
	inSQ, inDQ := false, false
	depth := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if inDQ {
			b.WriteByte(c)
			if c == '\\' {
				if i+1 < len(s) {
					i++
					b.WriteByte(s[i])
				}
				continue
			}
			if c == '"' {
				inDQ = false
			}
			continue
		}
		if inSQ {
			b.WriteByte(c)
			if c == '\'' {
				inSQ = false
			}
			continue
		}
		switch c {
		case '\'':
			inSQ = true
			b.WriteByte(c)
		case '"':
			inDQ = true
			b.WriteByte(c)
		case '{', '[':
			depth++
			b.WriteByte(c)
		case '}', ']':
			depth--
			b.WriteByte(c)
		case ',':
			if depth == 0 {
				parts = append(parts, b.String())
				b.Reset()
				continue
			}
			b.WriteByte(c)
		default:
			b.WriteByte(c)
		}
	}
	if b.Len() > 0 {
		parts = append(parts, b.String())
	}
	return parts
}

func tomlishToJSON(s string) string {
	// best-effort: single quotes -> double quotes
	return strings.ReplaceAll(s, "'", `"`)
}

func extractExamples(help, defaultRaw string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			return
		}
		seen[v] = true
		out = append(out, v)
	}
	for _, line := range strings.Split(help, "\n") {
		line = strings.TrimSpace(line)
		if eq := strings.Index(line, " = "); eq > 0 {
			rhs := strings.TrimSpace(line[eq+3:])
			if rhs != "" && (strings.ContainsAny(rhs, `"'[]`) || strings.Contains(rhs, "=") == false) {
				add(rhs)
			}
		}
		// backtick snippets
		for {
			i := strings.Index(line, "`")
			if i < 0 {
				break
			}
			rest := line[i+1:]
			j := strings.Index(rest, "`")
			if j < 0 {
				break
			}
			add(rest[:j])
			line = rest[j+1:]
		}
	}
	if strings.TrimSpace(defaultRaw) != "" {
		add(strings.TrimSpace(defaultRaw))
	}
	if len(out) > 6 {
		out = out[:6]
	}
	return out
}

func hasWarning(help string) bool {
	u := strings.ToUpper(help)
	return strings.Contains(u, "WARNING") || strings.Contains(u, "!!!") || strings.Contains(u, "DO NOT ENABLE")
}

func nonEmpty(ss []string) []string {
	out := make([]string, 0, len(ss))
	for _, s := range ss {
		if strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}

func splitKeepNL(s string) []string {
	if s == "" {
		return nil
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	return strings.SplitAfter(s, "\n")
}

func stripNL(s string) string {
	return strings.TrimRight(s, "\r\n")
}
