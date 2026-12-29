package topology

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
)

// PreviewMarkKey is the service variable that marks a change's preview
// service (docs/spec-mate.md §2.8e): set in the import that creates it and
// never changed. A ZCP_* name is hidden from every vault.
const PreviewMarkKey = "ZCP_PREVIEW"

// PreviewRole is why a change's preview of a part runs: the change touches
// the part, or the part calls one it touches and comes along at its
// repository's main.
type PreviewRole string

const (
	PreviewChanged PreviewRole = "changed"
	PreviewCaller  PreviewRole = "caller"
)

// PreviewMark names the change a preview service runs for (its number,
// which names it in its application, whatever repository it touches), the
// part (the hostname of the part's main's preview), its role and the change's
// application.
type PreviewMark struct {
	Number int         `json:"number"`
	Part   string      `json:"part"`
	Role   PreviewRole `json:"role"`
	// App is empty on a mark an earlier zcp wrote.
	App string `json:"app,omitempty"`
}

// Of reports whether the mark names change number of application app. One
// that names no application is taken as app's.
func (m PreviewMark) Of(app string, number int) bool {
	return m.Number == number && !m.Elsewhere(app)
}

// Elsewhere reports whether the mark names another application than app.
func (m PreviewMark) Elsewhere(app string) bool { return m.App != "" && m.App != app }

// Encode is the mark's value: compact JSON in the contract's field order.
func (m PreviewMark) Encode() string {
	raw, err := json.Marshal(m)
	if err != nil {
		return ""
	}
	return string(raw)
}

// ParsePreviewMark reads a mark's value. A value that does not decode into a
// whole mark is no mark: its service is no preview.
func ParsePreviewMark(value string) (PreviewMark, bool) {
	var mark PreviewMark
	decoder := json.NewDecoder(strings.NewReader(value))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&mark) != nil || decoder.More() {
		return PreviewMark{}, false
	}
	if mark.Number <= 0 || mark.Part == "" || mark.Role != PreviewChanged && mark.Role != PreviewCaller {
		return PreviewMark{}, false
	}
	return mark, true
}

// previewHostnameMax is the longest Zerops hostname.
const previewHostnameMax = 25

// PreviewServiceName is the hostname a change's new preview of the part
// whose main's preview is stage takes (docs/spec-mate.md §2.8e):
// `<part>c<number>`, `<part>` the stage's hostname without a trailing
// `stage`, cut from its end until the name fits; a name taken reports true
// moves to `<part>c<number>x2` … `x9`. False when all nine are taken.
func PreviewServiceName(stage string, number int, taken func(string) bool) (string, bool) {
	part := strings.TrimSuffix(stage, "stage")
	if part == "" {
		part = stage
	}
	for try := 1; try <= 9; try++ {
		suffix := "c" + strconv.Itoa(number)
		if try > 1 {
			suffix += "x" + strconv.Itoa(try)
		}
		base := part[:min(len(part), max(previewHostnameMax-len(suffix), 0))]
		if base == "" {
			return "", false
		}
		if name := base + suffix; !taken(name) {
			return name, true
		}
	}
	return "", false
}

var previewNameShape = regexp.MustCompile(`^[a-z0-9]+c[1-9][0-9]*(x[2-9])?$`)

// CanBePreviewName reports whether hostname has the shape PreviewServiceName
// gives. A service of any other name carries no mark zcp set, so its
// variables need no read to tell it is no preview; one of this shape is a
// preview only when its mark says so.
func CanBePreviewName(hostname string) bool {
	return len(hostname) <= previewHostnameMax && previewNameShape.MatchString(hostname)
}
