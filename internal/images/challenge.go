package images

import "strings"

// bearerChallenge is the parameters, their names in lower case, of the first
// Bearer challenge in header that names a realm; nil when there is none. header
// is the WWW-Authenticate lines, each of which can hold several challenges.
func bearerChallenge(header []string) map[string]string {
	for _, line := range header {
		for _, c := range challenges(line) {
			if _, ok := c.params["realm"]; ok && strings.EqualFold(c.scheme, "Bearer") {
				return c.params
			}
		}
	}
	return nil
}

type challenge struct {
	scheme string
	params map[string]string
}

// challenges reads `scheme name=value, name="value", scheme …`. A word that no
// "=" follows begins the next challenge. An unquoted value goes to the next comma
// or blank, because a realm is a URL and some servers do not quote it.
func challenges(line string) []challenge {
	const blank = " \t"
	var out []challenge
	for {
		line = strings.TrimLeft(line, blank+",")
		if line == "" {
			return out
		}
		end := strings.IndexAny(line, blank+",=")
		if end < 0 {
			end = len(line)
		}
		word, rest := line[:end], strings.TrimLeft(line[end:], blank)
		if !strings.HasPrefix(rest, "=") {
			out = append(out, challenge{word, map[string]string{}})
			line = rest
			continue
		}
		var value string
		value, line = paramValue(strings.TrimLeft(rest[1:], blank))
		if len(out) > 0 {
			out[len(out)-1].params[strings.ToLower(word)] = value
		}
	}
}

func paramValue(s string) (value, rest string) {
	if !strings.HasPrefix(s, `"`) {
		if end := strings.IndexAny(s, " \t,"); end >= 0 {
			return s[:end], s[end:]
		}
		return s, ""
	}
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '"':
			return b.String(), s[i+1:]
		case '\\':
			if i++; i == len(s) {
				return b.String(), ""
			}
		}
		b.WriteByte(s[i])
	}
	return b.String(), "" // never closed
}
