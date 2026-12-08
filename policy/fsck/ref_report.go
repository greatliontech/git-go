package fsck

import "github.com/greatliontech/git-go/lib/check"

// RefFinding records one policy-classified observation from reference verification.
type RefFinding struct {
	Check             check.ID
	DefaultSeverity   check.Severity
	EffectiveSeverity check.Severity
	RefName           string
	Path              string
	Line              int
	Detail            string
	Evidence          []byte
}

// RefVerifyReport aggregates reference verification findings and subject coverage.
type RefVerifyReport struct {
	Findings   []RefFinding
	Examined   []string
	Unexamined []string
}

// HasErrors reports whether r contains any finding whose EffectiveSeverity is
// error or fatal.
func (r RefVerifyReport) HasErrors() bool {
	for _, f := range r.Findings {
		if f.EffectiveSeverity == check.SeverityError || f.EffectiveSeverity == check.SeverityFatal {
			return true
		}
	}
	return false
}

// FindingsFor returns all findings in r matching id.
func (r RefVerifyReport) FindingsFor(id check.ID) []RefFinding {
	var out []RefFinding
	for _, f := range r.Findings {
		if f.Check == id {
			out = append(out, f)
		}
	}
	return out
}

// MergeRefReports combines the findings and examined/unexamined subjects of a and b
// in order without aliasing either input report's backing slices.
func MergeRefReports(a, b RefVerifyReport) RefVerifyReport {
	var out RefVerifyReport
	if len(a.Findings)+len(b.Findings) > 0 {
		out.Findings = make([]RefFinding, 0, len(a.Findings)+len(b.Findings))
		out.Findings = append(out.Findings, a.Findings...)
		out.Findings = append(out.Findings, b.Findings...)
	}
	if len(a.Examined)+len(b.Examined) > 0 {
		out.Examined = make([]string, 0, len(a.Examined)+len(b.Examined))
		out.Examined = append(out.Examined, a.Examined...)
		out.Examined = append(out.Examined, b.Examined...)
	}
	if len(a.Unexamined)+len(b.Unexamined) > 0 {
		out.Unexamined = make([]string, 0, len(a.Unexamined)+len(b.Unexamined))
		out.Unexamined = append(out.Unexamined, a.Unexamined...)
		out.Unexamined = append(out.Unexamined, b.Unexamined...)
	}
	return out
}
