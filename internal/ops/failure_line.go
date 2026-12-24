package ops

import (
	"regexp"
	"strings"
)

// A failed build's or start's one line, picked here for every place that
// quotes it: the Preview's card, the stand-up's verdict, a deploy's result.

var (
	ansiCode = regexp.MustCompile(`\x1b\[[0-9;]*[A-Za-z]`)
	// The builder's word that a command ended: ✅ or ❌, between two rules.
	commandEnd = regexp.MustCompile(`^━+\s+(✅|❌)\s+(.*?)\s+━+$`)

	// The mark a package manager sets on every line it writes about a failure,
	// and the code npm repeats after it.
	npmPrefix  = regexp.MustCompile(`^npm (?:error|ERR!)(?:\s+(?:\d{3}|E[A-Z]{3,}|notarget|engine|enoent)\b)?\s*`)
	yarnPrefix = regexp.MustCompile(`^➤ YN\d+: [·│┌└]?\s*`)
	// Marks a person's line is read without: pnpm's code, yarn's second
	// "error", composer's bullet, and pip's list of every version it found.
	marks     = regexp.MustCompile(`^(ERR_PNPM_\w+[\s\pZ]+|error (Error: )|- )`)
	pipOffers = regexp.MustCompile(` \(from versions: .*\)$`)

	// npm's own fields of a failure, which name no cause.
	npmField = regexp.MustCompile(`^(code|syscall|path|errno|command|dest|cwd|workspace|location|signal)\b`)
	// Lines that carry no cause: stack frames, a command's echo, warnings, and
	// pointers to a log file, a report or a manual.
	noCause = regexp.MustCompile(`(?i)^(at |file "|\^|\||#\d+ |> |\$ |require stack|traceback|stack trace|thrown in |node\.js v|\[notice\]|npm (notice|warn)|(info|warning|warn|verbose|debug|notice)\b|gyp (info|verb|http)|[✅━┏┃┗▒])` +
		`|complete log of this run|for a full report|for more information|see a list of scripts|^\S+\.(log|txt)$|^(read|see|visit)\b.*https?://`)
	// Lines that say only that something failed, and not what.
	onlyFailed = regexp.MustCompile(`(?i)\bcommand failed\b|\bexit(ed)? (with )?((exit|error|status) )?code\b|\breturned with error code\b|\blifecycle script\b|\belifecycle\b|^error: could not compile\b.*\bdue to\b` +
		`|^\W*(build|compilation|x build) failed\b|^error during build|^failed to compile\.?$|^your requirements could not be resolved|unable to resolve dependency tree|^(--- )?fail\b|^failed with errors in|^some errors have`)

	memoryAlert = regexp.MustCompile(`(?i)\boom (alert|killed)\b|\boom-kill|\bout of memory\b`)
	// A compiler's or a test's line that starts with its place: main.go:4:2: …
	atPlace    = regexp.MustCompile(`^[\w@./\\-]+\.\w+:\d+(:\d+)?:\s+(\S+)`)
	namesCause = regexp.MustCompile(`(?i)^error\[\w+\]:|^err_[a-z_]+[\s\pZ]|^\[build error\]|^(missing|invalid): .* lock file$`)
	// Words of a failure no mark names; the wider ones only a build's own
	// output earns, since a running app writes them of its requests.
	failureWords = regexp.MustCompile(`(?i)\bnot found\b|\bundefined\b|\bpermission denied\b|\bno such file\b|\bkilled\b`)
	buildWords   = regexp.MustCompile(`(?i)\b(could not|cannot|can't|can only|unable to|failed to|no matching|no space left|missing|invalid|forbidden|refused|unauthorized|denied|unsupported|not compatible|not available)\b|\b(does not|doesn't) (satisfy|exist|match)\b|\bnot in the npm registry\b`)

	placeAfter  = regexp.MustCompile(`^--> (\S+:\d+:\d+)$`)
	placeBefore = regexp.MustCompile(`^\S+\.\w+:\d+:\d+$`)
)

const buildWrapper = "[build error] running build commands failed"

// What a log line says of a failure, the plainest first.
const (
	saysNothing = iota
	saysFailed
	saysOutput
	saysTool
	saysWords
	saysCause
	saysMemory
)

type failureLogLine struct {
	text string
	// entry is the log entry the line came in.
	entry int
	says  int
}

// BuildFailureLine is the line of a failed build's log that names its cause:
// the first one of the command that failed. When none names it, it is the
// command with the last lines it wrote, never a pointer to a log file; "" for
// a log that tells of no failure. It is not redacted.
func BuildFailureLine(entries []string) string {
	line, _ := buildFailure(entries)
	return line
}

// RuntimeFailureLine is the last line of a container's log that names a
// failure, "" when none does. It is not redacted.
func RuntimeFailureLine(entries []string) string {
	lines := readFailureLines(entries, false)
	at := -1
	for i, line := range lines {
		if line.says >= saysWords && (at < 0 || line.says >= lines[at].says) {
			at = i
		}
	}
	if at < 0 {
		return ""
	}
	return quoteFailure(lines, at)
}

// buildFailure is BuildFailureLine with the entry the line came in, -1 when
// the log names no cause.
func buildFailure(entries []string) (string, int) {
	lines := readFailureLines(entries, true)
	for i, line := range lines {
		if line.says == saysMemory {
			return line.text, lines[i].entry
		}
	}
	command, lines := failedCommand(lines)
	at := -1
	for i, line := range lines {
		if line.says >= saysTool && (at < 0 || line.says > lines[at].says) {
			at = i
		}
	}
	if at >= 0 {
		return quoteFailure(lines, at), lines[at].entry
	}
	var wrote []string
	failed := ""
	for _, line := range lines {
		switch line.says {
		case saysOutput:
			wrote = append(wrote, line.text)
		case saysFailed:
			failed = line.text
		}
	}
	const lastLines = 2
	last := strings.Join(wrote[max(0, len(wrote)-lastLines):], " / ")
	switch {
	case command != "" && last != "":
		return command + " failed: " + last, -1
	case command != "":
		return command + " failed", -1
	case last != "":
		return last, -1
	}
	return failed, -1
}

// failedCommand is the command the builder marks as failed and what it wrote:
// the lines since the command or the builder's frame before it. Without that
// mark it is every line since the last command that passed.
func failedCommand(lines []failureLogLine) (string, []failureLogLine) {
	command, end := "", len(lines)
	for i, line := range lines {
		if m := commandEnd.FindStringSubmatch(line.text); m != nil && m[1] == "❌" {
			command, end = m[2], i
		}
	}
	start := 0
	for i, line := range lines[:end] {
		if commandEnd.MatchString(line.text) || strings.HasPrefix(line.text, "┃") {
			start = i + 1
		}
	}
	return command, lines[start:end]
}

func readFailureLines(entries []string, build bool) []failureLogLine {
	var lines []failureLogLine
	for i, entry := range entries {
		for raw := range strings.SplitSeq(entry, "\n") {
			if text := strings.TrimSpace(ansiCode.ReplaceAllString(raw, "")); text != "" {
				lines = append(lines, readFailureLine(text, i, build))
			}
		}
	}
	return lines
}

func readFailureLine(text string, entry int, build bool) failureLogLine {
	npm := npmPrefix.FindString(text)
	said := strings.TrimSpace(yarnPrefix.ReplaceAllString(text[len(npm):], ""))
	line := failureLogLine{text: said, entry: entry}
	place := atPlace.FindStringSubmatch(said)
	switch {
	case said == "", noCause.MatchString(said), npm != "" && npmField.MatchString(said):
		return line
	case memoryAlert.MatchString(said):
		line.says = saysMemory
	case strings.EqualFold(said, buildWrapper), onlyFailed.MatchString(said):
		line.says = saysFailed
	case IsErrorLogLine(said), namesCause.MatchString(said), build && place != nil && !strings.HasPrefix(place[2], "warning") && !strings.HasPrefix(place[2], "note"):
		line.says = saysCause
	case failureWords.MatchString(said), build && buildWords.MatchString(said):
		line.says = saysWords
	case npm != "":
		line.says = saysTool
	default:
		line.says = saysOutput
	}
	line.text = marks.ReplaceAllString(pipOffers.ReplaceAllString(line.text, ""), "$2")
	return line
}

// quoteFailure is line at in the words a person reads: with the line it
// introduces when it ends in a colon, and with the place a compiler names on
// a line of its own.
func quoteFailure(lines []failureLogLine, at int) string {
	text := lines[at].text
	if at+1 < len(lines) {
		next := lines[at+1].text
		if place := placeAfter.FindStringSubmatch(next); place != nil {
			return text + " (" + place[1] + ")"
		}
		if strings.HasSuffix(text, ":") && lines[at+1].says != saysNothing {
			return text + " " + next
		}
	}
	if at > 0 && placeBefore.MatchString(lines[at-1].text) {
		return text + " (" + lines[at-1].text + ")"
	}
	return text
}
