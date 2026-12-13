package weblog

import (
	"bytes"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Status is an access log line's HTTP status: the three digits after the
// quoted request, where the combined and common formats (nginx's and
// Apache's defaults) put it. 0 when the line isn't in that shape; it still
// counts as a request.
func Status(line []byte) int {
	i := bytes.IndexByte(line, '"')
	if i < 0 {
		return 0
	}
	j := bytes.IndexByte(line[i+1:], '"')
	if j < 0 {
		return 0
	}
	rest := line[i+1+j+1:]
	if len(rest) < 4 || rest[0] != ' ' || (len(rest) > 4 && rest[4] != ' ' && rest[4] != '\n' && rest[4] != '\r') {
		return 0
	}
	n := 0
	for _, c := range rest[1:4] {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + int(c-'0')
	}
	return n
}

var levels = map[string]int{"emerg": 0, "alert": 1, "crit": 2, "error": 3, "warn": 4, "notice": 5, "info": 6, "debug": 7}

// Serious says a level is worth counting: crit, alert and emerg. Errors are
// what a web server logs for every missing file and closed connection.
func Serious(level string) bool { l, ok := levels[level]; return ok && l <= 2 }

var (
	nginxIDs   = regexp.MustCompile(`^\d+#\d+: (\*\d+ )?`)
	apacheTags = regexp.MustCompile(`^(\[(pid|client|remote) (\[[^\]]*\]|[^\]])*\] )+`)
	addrs      = regexp.MustCompile(`\b\d{1,3}(\.\d{1,3}){3}(:\d+)?\b|\[[0-9a-fA-F:]*:[0-9a-fA-F:.]*\](:\d+)?`)
)

// ErrorLine finds an error log line's level and message, in nginx's
// format (`2026/12/13 16:05:01 [alert] 12#12: *3 message, client: …`) or
// Apache 2.4's (`[Sun Dec 13 …] [mpm_event:alert] [pid 9] message`). The
// message loses what changes from one line to the next and could say who
// a visitor was: the process and connection numbers, and from ", client:"
// or ", referer:" on; addresses left in it become "<addr>". ok is false for
// a line in neither shape.
func ErrorLine(line []byte) (level, msg string, ok bool) {
	s := strings.TrimRight(string(line), "\r\n")
	for tries := 0; tries < 2; tries++ {
		i := strings.IndexByte(s, '[')
		if i < 0 {
			return "", "", false
		}
		j := strings.IndexByte(s[i:], ']')
		if j < 0 {
			return "", "", false
		}
		tag := s[i+1 : i+j]
		s = strings.TrimLeft(s[i+j+1:], " ")
		if k := strings.LastIndexByte(tag, ':'); k >= 0 {
			tag = tag[k+1:]
		}
		if strings.HasPrefix(tag, "trace") {
			tag = "debug"
		}
		if _, known := levels[tag]; !known {
			continue // Apache's first bracket is the time
		}
		s = nginxIDs.ReplaceAllString(s, "")
		s = apacheTags.ReplaceAllString(s, "")
		for _, cut := range []string{", client: ", ", referer: "} {
			if k := strings.Index(s, cut); k >= 0 {
				s = s[:k]
			}
		}
		s = addrs.ReplaceAllString(s, "<addr>")
		s = strings.ToValidUTF8(strings.TrimSpace(s), "?")
		if utf8.RuneCountInString(s) > 200 {
			s = string([]rune(s)[:199]) + "…"
		}
		return tag, s, s != ""
	}
	return "", "", false
}

// Site names an access log's site after its file:
// git-example-org_access.log is git-example-org, access.log is "default".
func Site(path string) string {
	base := filepath.Base(path)
	for _, suf := range []string{"_access.log", "-access.log", ".access.log", "access.log", "_access_log", "-access_log", "access_log"} {
		if strings.HasSuffix(base, suf) {
			if name := strings.TrimSuffix(base, suf); name != "" {
				return name
			}
			return "default"
		}
	}
	return strings.TrimSuffix(base, ".log")
}

// Server guesses which web server wrote a log, for alert titles.
func Server(path string) string {
	switch p := strings.ToLower(path); {
	case strings.Contains(p, "nginx"):
		return "nginx"
	case strings.Contains(p, "apache"), strings.Contains(p, "httpd"):
		return "Apache"
	}
	return filepath.Base(path)
}
