package config

import (
	"regexp"
	"strings"
)

// Existing sites bring a .env that python-dotenv used to read, so this follows
// its rules. They differ from those of the usual Go package in ways that would
// silently change a password: only ${NAME} is expanded, never $NAME, and a line
// that makes no sense is skipped instead of stopping the site.
var (
	envExport   = regexp.MustCompile(`^[^\S\n]*(?:export[^\S\n]+)?`)
	envKey      = regexp.MustCompile(`^(?:'([^'\n]+)'|([^=#'\s][^=#\s]*))[^\S\n]*`)
	envSingle   = regexp.MustCompile(`(?s)^'((?:\\.|[^'\\])*)'`)
	envDouble   = regexp.MustCompile(`(?s)^"((?:\\.|[^"\\])*)"`)
	envComment  = regexp.MustCompile(`\s+#.*`)
	envRest     = regexp.MustCompile(`^[^\S\n]*(?:#[^\n]*)?(?:\n|$)`)
	envVariable = regexp.MustCompile(`\$\{([^}:]*)(?::-([^}]*))?\}`)

	envSingleEscapes = strings.NewReplacer(`\\`, `\`, `\'`, `'`)
	envDoubleEscapes = strings.NewReplacer(`\\`, `\`, `\'`, `'`, `\"`, `"`, `\a`, "\a", `\b`, "\b",
		`\f`, "\f", `\n`, "\n", `\r`, "\r", `\t`, "\t", `\v`, "\v")
)

// parseDotenv returns the variables that text sets, and the lines it could not
// make sense of. lookup is the real environment, which wins inside ${NAME}.
func parseDotenv(text string, lookup func(string) (string, bool)) (vars map[string]string, skipped []int) {
	vars = map[string]string{}
	text = strings.TrimPrefix(text, "\uFEFF")
	text = strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(text)
	line := 1
	for text != "" {
		statement, ok := 0, true
		if blank := envRest.FindString(text); blank != "" {
			statement = len(blank)
		} else {
			var key, value string
			var set bool
			key, value, set, statement, ok = parseBinding(text)
			switch {
			case ok && set:
				vars[key] = expandEnv(value, vars, lookup)
			case ok:
				delete(vars, key)
			default:
				skipped = append(skipped, line)
				statement = len(text)
				if i := strings.IndexByte(text, '\n'); i >= 0 {
					statement = i + 1
				}
			}
		}
		line += strings.Count(text[:statement], "\n")
		text = text[statement:]
	}
	return vars, skipped
}

// parseBinding reads one KEY=value at the start of text and returns its length.
// A key on its own is valid: it undoes an earlier line.
func parseBinding(text string) (key, value string, set bool, length int, ok bool) {
	rest := text[len(envExport.FindString(text)):]
	m := envKey.FindStringSubmatch(rest)
	if m == nil {
		return "", "", false, 0, false
	}
	key, rest = m[1]+m[2], rest[len(m[0]):]
	if after, found := strings.CutPrefix(rest, "="); found {
		set = true
		rest = strings.TrimLeft(after, " \t\f\v")
		switch {
		case strings.HasPrefix(rest, "#") && rest != after: // NAME= # comment
		case strings.HasPrefix(rest, "'"), strings.HasPrefix(rest, `"`):
			quoted, escapes := envSingle, envSingleEscapes
			if rest[0] == '"' {
				quoted, escapes = envDouble, envDoubleEscapes
			}
			q := quoted.FindStringSubmatch(rest)
			if q == nil {
				return "", "", false, 0, false
			}
			value, rest = escapes.Replace(q[1]), rest[len(q[0]):]
		default:
			value, _, _ = strings.Cut(rest, "\n")
			rest = rest[len(value):]
			value = strings.TrimRight(envComment.ReplaceAllString(value, ""), " \t\f\v")
		}
	}
	end := envRest.FindString(rest)
	if end == "" && rest != "" {
		return "", "", false, 0, false
	}
	return key, value, set, len(text) - len(rest) + len(end), true
}

func expandEnv(value string, vars map[string]string, lookup func(string) (string, bool)) string {
	return envVariable.ReplaceAllStringFunc(value, func(ref string) string {
		m := envVariable.FindStringSubmatch(ref)
		if v, ok := lookup(m[1]); ok {
			return v
		}
		if v, ok := vars[m[1]]; ok {
			return v
		}
		return m[2]
	})
}
