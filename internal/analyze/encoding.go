package analyze

import (
	"fmt"
	"strings"
)

// PythonEncoding returns the source encoding python decodes a file with,
// when its coding declaration (PEP 263) names one other than UTF-8, and the
// line the declaration is on. Python reads a declaration on the first line,
// or on the second when the first is blank or a comment, and so does this:
// a test holds it to python's own tokenize.detect_encoding.
//
// A declaration is how text the review shows as a comment can run. Under
// "# coding: utf-7", "+AAo-" is a newline; under "# coding: unicode_escape",
// so is a plain "\n". Python 3.14 ran the code after both. Python honors a
// declaration in a file it runs and in a script it reads from stdin, not in
// a `python -c` string.
func PythonEncoding(src string) (string, int) {
	src = strings.TrimPrefix(src, "\uFEFF") // python reads past a BOM
	lines := strings.SplitN(src, "\n", 3)
	for i, line := range lines[:min(2, len(lines))] {
		if name, ok := codingSpec(line); ok {
			if utf8Name(name) {
				return "", 0
			}
			return name, i + 1
		}
		if !blankOrComment(line) {
			break
		}
	}
	return "", 0
}

// codingSpec finds a coding declaration in a comment line, as python's
// tokenizer does: ^[ \t\f]*#.*?coding[:=][ \t]*([-\w.]+), in ASCII.
func codingSpec(line string) (string, bool) {
	t := strings.TrimLeft(line, " \t\f")
	if !strings.HasPrefix(t, "#") {
		return "", false
	}
	for i := strings.Index(t, "coding"); i >= 0; {
		if rest := t[i+len("coding"):]; rest != "" && (rest[0] == ':' || rest[0] == '=') {
			name := strings.TrimLeft(rest[1:], " \t")
			end := 0
			for end < len(name) && (isAlnum(name[end]) || strings.IndexByte("-_.", name[end]) >= 0) {
				end++
			}
			if end > 0 {
				return name[:end], true
			}
		}
		next := strings.Index(t[i+1:], "coding")
		if next < 0 {
			break
		}
		i += 1 + next
	}
	return "", false
}

// blankOrComment reports whether a line holds nothing but blanks and a
// comment. Python looks for a declaration on the second line only after one.
func blankOrComment(line string) bool {
	t := strings.TrimLeft(line, " \t\f")
	return t == "" || t[0] == '#' || t[0] == '\r'
}

// utf8Name reports whether python decodes a declared encoding as UTF-8:
// its tokenizer maps utf-8 and utf-8-anything to it, with _ read as -, and
// its codec registry knows UTF-8 by a few more names.
func utf8Name(name string) bool {
	lower := strings.ToLower(name)
	if t := strings.ReplaceAll(lower, "_", "-"); t == "utf-8" || strings.HasPrefix(t, "utf-8-") {
		return true
	}
	codec := codecName(lower)
	switch codec {
	case "utf_8", "utf_8_sig":
		return true
	}
	// The registry tries an alias with its dots read as underscores too.
	for _, alias := range []string{codec, strings.ReplaceAll(codec, ".", "_")} {
		switch alias {
		case "cp65001", "u8", "utf", "utf8", "utf8_ucs2", "utf8_ucs4":
			return true
		}
	}
	return false
}

// codecName normalizes an encoding name as python's codec registry does:
// each run of characters other than letters, digits and dots becomes one
// underscore, and none leads.
func codecName(name string) string {
	var sb strings.Builder
	punct := false
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !isAlnum(c) && c != '.' {
			punct = true
			continue
		}
		if punct && sb.Len() > 0 {
			sb.WriteByte('_')
		}
		sb.WriteByte(c)
		punct = false
	}
	return sb.String()
}

func isAlnum(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
}

// encodingDetail explains a coding declaration in src that has python read
// it in an encoding other than UTF-8, and returns the line it is on, or ""
// when there is none. what names the text. certain says it is the request's
// own python script: python runs it, and the flag's line says where the
// declaration is. Otherwise python only might, and the detail says where.
func encodingDetail(what, src string, certain bool) (string, int) {
	enc, at := PythonEncoding(src)
	if enc == "" {
		return "", 0
	}
	where := " on its first line"
	if at == 2 {
		where = " on its second line"
	}
	reads := "python, if it runs it, decodes it"
	if certain {
		where, reads = "", "python decodes it"
	}
	return fmt.Sprintf("%s declares the source encoding %s%s: %s that way, not as the UTF-8 shown here, "+
		"so a line that reads as a comment can run", what, enc, where, reads), at
}
