package bisect

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/greatliontech/git-go/lib/quote"
	"github.com/greatliontech/git-go/object"
	revbisect "github.com/greatliontech/git-go/revision/bisect"
)

// LogResult holds the exact native `BISECT_LOG` bytes alongside decoded
// structured [revbisect.LogRecord] entries.
type LogResult struct {
	Raw     []byte
	Records []revbisect.LogRecord
}

func trimLogLineEnd(line string) string {
	line = strings.TrimSuffix(line, "\n")
	line = strings.TrimSuffix(line, "\r")
	return line
}

func parseBracketedCommitComment(rest string, format object.Format) (oid object.ID, subject string, ok bool) {
	if !strings.HasPrefix(rest, "[") {
		return object.ID{}, "", false
	}
	closeIdx := strings.IndexByte(rest, ']')
	if closeIdx <= 1 {
		return object.ID{}, "", false
	}
	hexStr := rest[1:closeIdx]
	var id object.ID
	var err error
	if format.Valid() {
		id, err = object.ParseID(format, hexStr)
	} else if len(hexStr) == object.SHA256.HexSize() {
		id, err = object.ParseID(object.SHA256, hexStr)
	} else {
		id, err = object.ParseID(object.SHA1, hexStr)
	}
	if err != nil {
		return object.ID{}, "", false
	}
	tail := rest[closeIdx+1:]
	tail = strings.TrimPrefix(tail, " ")
	return id, tail, true
}

func parseWaitingComment(line string) (revbisect.LogRecord, bool) {
	// Formats:
	// 1) "# status: waiting for both '<good>' and '<bad>' commits"
	// 2) "# status: waiting for '<bad>' commit, <N> '<good>' commit(s) known"
	// 3) "# status: waiting for '<good>' commit(s), '<bad>' commit known"
	const prefix = "# status: waiting for "
	if !strings.HasPrefix(line, prefix) {
		return revbisect.LogRecord{}, false
	}
	rest := line[len(prefix):]
	if afterBoth, ok := strings.CutPrefix(rest, "both '"); ok {
		q1 := strings.IndexByte(afterBoth, '\'')
		if q1 <= 0 {
			return revbisect.LogRecord{}, false
		}
		goodTerm := afterBoth[:q1]
		mid, ok := strings.CutPrefix(afterBoth[q1+1:], " and '")
		if !ok {
			return revbisect.LogRecord{}, false
		}
		q2 := strings.IndexByte(mid, '\'')
		if q2 <= 0 || mid[q2+1:] != " commits" {
			return revbisect.LogRecord{}, false
		}
		badTerm := mid[:q2]
		return revbisect.LogRecord{
			Kind:        revbisect.LogKindWaiting,
			Term:        badTerm,
			GoodTerm:    goodTerm,
			MissingBad:  true,
			MissingGood: true,
		}, true
	}
	if !strings.HasPrefix(rest, "'") {
		return revbisect.LogRecord{}, false
	}
	rest = rest[1:]
	q1 := strings.IndexByte(rest, '\'')
	if q1 <= 0 {
		return revbisect.LogRecord{}, false
	}
	firstTerm := rest[:q1]
	afterFirst := rest[q1+1:]
	if mid, ok := strings.CutPrefix(afterFirst, " commit(s), '"); ok {
		q2 := strings.IndexByte(mid, '\'')
		if q2 <= 0 || mid[q2+1:] != " commit known" {
			return revbisect.LogRecord{}, false
		}
		badTerm := mid[:q2]
		return revbisect.LogRecord{
			Kind:        revbisect.LogKindWaiting,
			Term:        badTerm,
			GoodTerm:    firstTerm,
			MissingGood: true,
		}, true
	}
	if mid, ok := strings.CutPrefix(afterFirst, " commit, "); ok {
		sp := strings.IndexByte(mid, ' ')
		if sp <= 0 {
			return revbisect.LogRecord{}, false
		}
		cnt, err := strconv.Atoi(mid[:sp])
		if err != nil || cnt < 0 {
			return revbisect.LogRecord{}, false
		}
		afterCnt, ok := strings.CutPrefix(mid[sp+1:], "'")
		if !ok {
			return revbisect.LogRecord{}, false
		}
		q2 := strings.IndexByte(afterCnt, '\'')
		if q2 <= 0 {
			return revbisect.LogRecord{}, false
		}
		goodTerm := afterCnt[:q2]
		tail := afterCnt[q2+1:]
		if tail != " commit known" && tail != " commits known" {
			return revbisect.LogRecord{}, false
		}
		return revbisect.LogRecord{
			Kind:       revbisect.LogKindWaiting,
			Term:       firstTerm,
			GoodTerm:   goodTerm,
			MissingBad: true,
			GoodCount:  cnt,
		}, true
	}
	return revbisect.LogRecord{}, false
}

func parseCommandLine(line string) (cmd string, argTail string, isCmd bool) {
	trimmed := strings.TrimLeft(line, " \t")
	var rest string
	switch {
	case strings.HasPrefix(trimmed, "git bisect"):
		rest = trimmed[len("git bisect"):]
	case strings.HasPrefix(trimmed, "git-bisect"):
		rest = trimmed[len("git-bisect"):]
	default:
		return "", "", false
	}
	if rest == "" {
		return "", "", false
	}
	if rest[0] != ' ' && rest[0] != '\t' {
		return "", "", false
	}
	rest = strings.TrimLeft(rest, " \t")
	if rest == "" {
		return "", "", true
	}
	end := 0
	for end < len(rest) && rest[end] != ' ' && rest[end] != '\t' {
		end++
	}
	cmd = rest[:end]
	argTail = strings.TrimSpace(rest[end:])
	return cmd, argTail, true
}

func splitQuotedOrBareArgv(operation, raw string) ([]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var out []string
	cur := raw
	for len(cur) > 0 {
		cur = strings.TrimLeft(cur, " \t")
		if cur == "" {
			break
		}
		if cur[0] == '\'' {
			tok, rest, err := quote.SQDequoteStep(cur)
			if err != nil {
				return nil, &InvalidOptionsError{
					Operation: operation,
					Option:    "Log",
					Value:     raw,
					Reason:    fmt.Sprintf("invalid single-quoted argument in log: %v", err),
					Cause:     err,
				}
			}
			if rest != "" && rest[0] != ' ' && rest[0] != '\t' {
				return nil, &InvalidOptionsError{
					Operation: operation,
					Option:    "Log",
					Value:     raw,
					Reason:    "unexpected bytes immediately following single-quoted argument",
				}
			}
			out = append(out, tok)
			cur = rest
			continue
		}
		end := 0
		for end < len(cur) && cur[end] != ' ' && cur[end] != '\t' {
			if cur[end] == '\'' {
				return nil, &InvalidOptionsError{
					Operation: operation,
					Option:    "Log",
					Value:     raw,
					Reason:    "unexpected quote inside unquoted argument",
				}
			}
			end++
		}
		out = append(out, cur[:end])
		cur = cur[end:]
	}
	return out, nil
}

// ParseLog decodes native `BISECT_LOG` bytes into structured
// [revbisect.LogRecord] entries without mutating input bytes.
func ParseLog(format object.Format, data []byte) ([]revbisect.LogRecord, error) {
	if len(data) == 0 {
		return nil, nil
	}
	rawLines := strings.SplitAfter(string(data), "\n")
	var out []revbisect.LogRecord

	type pendingComment struct {
		term     string
		commitID object.ID
		subject  string
	}
	var pending []pendingComment
	flushPendingAsInitial := func() {
		for _, pc := range pending {
			out = append(out, revbisect.LogRecord{
				Kind:     revbisect.LogKindInitialCommit,
				Term:     pc.term,
				CommitID: pc.commitID,
				Subject:  pc.subject,
			})
		}
		pending = pending[:0]
	}

	for _, rawLine := range rawLines {
		if rawLine == "" {
			continue
		}
		line := trimLogLineEnd(rawLine)
		if strings.TrimSpace(line) == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			if line == "# only skipped commits left to test" {
				flushPendingAsInitial()
				out = append(out, revbisect.LogRecord{Kind: revbisect.LogKindOnlySkippedLeft})
				continue
			}
			if wRec, ok := parseWaitingComment(line); ok {
				flushPendingAsInitial()
				out = append(out, wRec)
				continue
			}
			if afterFirst, ok := strings.CutPrefix(line, "# first '"); ok {
				q := strings.Index(afterFirst, "' commit: ")
				if q > 0 {
					if cid, subj, okID := parseBracketedCommitComment(afterFirst[q+len("' commit: "):], format); okID {
						flushPendingAsInitial()
						out = append(out, revbisect.LogRecord{
							Kind:     revbisect.LogKindFirstBad,
							Term:     afterFirst[:q],
							CommitID: cid,
							Subject:  subj,
						})
						continue
					}
				}
			}
			if afterPoss, ok := strings.CutPrefix(line, "# possible first '"); ok {
				q := strings.Index(afterPoss, "' commit: ")
				if q > 0 {
					if cid, subj, okID := parseBracketedCommitComment(afterPoss[q+len("' commit: "):], format); okID {
						flushPendingAsInitial()
						out = append(out, revbisect.LogRecord{
							Kind:     revbisect.LogKindPossibleFirstBad,
							Term:     afterPoss[:q],
							CommitID: cid,
							Subject:  subj,
						})
						continue
					}
				}
			}
			if afterHash, ok := strings.CutPrefix(line, "# "); ok {
				colon := strings.Index(afterHash, ": ")
				if colon > 0 {
					term := afterHash[:colon]
					if cid, subj, okID := parseBracketedCommitComment(afterHash[colon+2:], format); okID {
						pending = append(pending, pendingComment{
							term:     term,
							commitID: cid,
							subject:  subj,
						})
						continue
					}
				}
			}
			continue
		}

		cmd, argTail, isCmd := parseCommandLine(line)
		if !isCmd {
			continue
		}
		switch cmd {
		case "start":
			flushPendingAsInitial()
			args, err := splitQuotedOrBareArgv("ParseLog", argTail)
			if err != nil {
				return nil, err
			}
			out = append(out, revbisect.LogRecord{
				Kind: revbisect.LogKindStart,
				Args: args,
			})
		case "terms":
			flushPendingAsInitial()
			args, err := splitQuotedOrBareArgv("ParseLog", argTail)
			if err != nil {
				return nil, err
			}
			out = append(out, revbisect.LogRecord{
				Kind: revbisect.LogKindTerms,
				Args: args,
			})
		default:
			if cmd == "" {
				return nil, &InvalidOptionsError{
					Operation: "ParseLog",
					Option:    "Command",
					Reason:    "missing git bisect subcommand in log",
				}
			}
			var matched pendingComment
			if len(pending) > 0 && pending[len(pending)-1].term == cmd {
				matched = pending[len(pending)-1]
				pending = pending[:len(pending)-1]
				flushPendingAsInitial()
			} else {
				flushPendingAsInitial()
			}
			cid := matched.commitID
			if !cid.IsSet() && argTail != "" {
				if format.Valid() {
					cid, _ = object.ParseID(format, argTail)
				} else if len(argTail) == object.SHA256.HexSize() {
					cid, _ = object.ParseID(object.SHA256, argTail)
				} else {
					cid, _ = object.ParseID(object.SHA1, argTail)
				}
			}
			out = append(out, revbisect.LogRecord{
				Kind:     revbisect.LogKindClassify,
				Term:     cmd,
				CommitID: cid,
				Operand:  argTail,
				Subject:  matched.subject,
			})
		}
	}
	flushPendingAsInitial()
	return out, nil
}

// Log reads `BISECT_LOG` from target without mutating repository or worktree
// state, returning both the exact raw bytes and decoded [revbisect.LogRecord]
// slice, or failing with [*PreconditionError] when no bisection is in progress.
func Log(ctx context.Context, target Target) (LogResult, error) {
	if ctx == nil {
		panic("bisect: nil context.Context in Log is misuse")
	}
	format, err := validateReadTarget("Log", target)
	if err != nil {
		return LogResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return LogResult{}, err
	}
	natSt, err := readTargetSnapshot(ctx, target)
	if err != nil {
		return LogResult{}, err
	}
	if natSt.Bisect == nil || len(bytes.TrimSpace(natSt.Bisect.Log)) == 0 {
		return LogResult{}, &PreconditionError{
			Operation: "Log",
			Rule:      "active-bisect",
			Reason:    "no bisection is in progress",
		}
	}
	raw := slices.Clone(natSt.Bisect.Log)
	records, err := ParseLog(format, raw)
	if err != nil {
		return LogResult{}, err
	}
	return LogResult{
		Raw:     raw,
		Records: records,
	}, nil
}
