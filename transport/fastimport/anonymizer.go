package fastimport

import (
	"encoding/binary"
	"fmt"
	"strings"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/reference"
)

// Anonymizer maps sensitive metadata and content tokens to deterministic
// synthetic substitutes during [Export] while preserving fast-import stream
// syntax, reference-namespace prefixes, identity timestamps, and referential
// consistency across an export run.
type Anonymizer interface {
	AnonymizePathSegment(segment string) string
	AnonymizeRefSegment(segment string) string
	AnonymizeIdentity(name, email string) (anonName, anonEmail string)
	AnonymizeBlob(id object.ID) []byte
	AnonymizeCommitMessage(message []byte) []byte
	AnonymizeTagMessage(message []byte) []byte
	AnonymizeObjectID(id object.ID) object.ID
}

// AnonymizeSeed maps a non-empty source token From to an explicit replacement
// To (or preserves From unchanged when To is unset) during anonymized [Export].
type AnonymizeSeed struct {
	From string
	To   opt.Val[string]
}

// ParseAnonymizeSeed splits a colon-delimited `"from"` or `"from:to"` seed
// string at the first colon into a typed [AnonymizeSeed].
func ParseAnonymizeSeed(raw string) (AnonymizeSeed, error) {
	if raw == "" {
		return AnonymizeSeed{}, &InvalidExportRequestError{
			Field:  "Anonymizer",
			Reason: "empty anonymize-map seed",
		}
	}
	from, to, hasColon := strings.Cut(raw, ":")
	if !hasColon {
		return AnonymizeSeed{From: from}, nil
	}
	if from == "" || to == "" {
		return AnonymizeSeed{}, &InvalidExportRequestError{
			Field:  "Anonymizer",
			Value:  raw,
			Reason: "anonymize-map seed from and to must both be non-empty",
		}
	}
	return AnonymizeSeed{
		From: from,
		To:   opt.Of(to),
	}, nil
}

type identPair struct {
	name  string
	email string
}

// DefaultAnonymizer is the standard stateful [Anonymizer] implementation.
//
// Construct one with [NewAnonymizer] to validate and apply optional
// [AnonymizeSeed] overrides, or use a zero-value `&DefaultAnonymizer{}` for
// unseeded anonymization. Instances maintain per-token counters and maps and
// are intended for sequential use on one export run (or across sequential
// incremental exports that wish to share consistent synthetic mappings).
type DefaultAnonymizer struct {
	seeds            map[string]string
	paths            map[string]string
	refs             map[string]string
	idents           map[identPair]identPair
	blobs            map[object.ID]string
	tagMsgs          map[string]string
	oids             map[object.ID]object.ID
	pathCounter      uint64
	refCounter       uint64
	identCounter     uint64
	blobCounter      uint64
	commitMsgCounter uint64
	tagMsgCounter    uint64
	oidCounter       uint64
}

// NewAnonymizer validates seeds and returns a [DefaultAnonymizer] configured
// with those overrides. When multiple seeds specify the same From token, the
// last seed wins.
func NewAnonymizer(seeds ...AnonymizeSeed) (*DefaultAnonymizer, error) {
	var seedMap map[string]string
	if len(seeds) > 0 {
		seedMap = make(map[string]string, len(seeds))
		for _, s := range seeds {
			if s.From == "" {
				return nil, &InvalidExportRequestError{
					Field:  "Anonymizer",
					Reason: "empty anonymize-map seed",
				}
			}
			to := s.From
			if explicitTo, ok := s.To.Get(); ok {
				if explicitTo == "" {
					return nil, &InvalidExportRequestError{
						Field:  "Anonymizer",
						Value:  s.From + ":",
						Reason: "anonymize-map seed from and to must both be non-empty",
					}
				}
				to = explicitTo
			}
			seedMap[s.From] = to
		}
	}
	return &DefaultAnonymizer{
		seeds: seedMap,
	}, nil
}

// AnonymizePathSegment maps one slash-free tree path component consistently.
func (a *DefaultAnonymizer) AnonymizePathSegment(segment string) string {
	if s, ok := a.seeds[segment]; ok {
		return s
	}
	if a.paths == nil {
		a.paths = make(map[string]string)
	}
	if v, ok := a.paths[segment]; ok {
		return v
	}
	a.pathCounter++
	v := fmt.Sprintf("p%d", a.pathCounter)
	a.paths[segment] = v
	return v
}

// AnonymizeRefSegment maps one slash-free reference component consistently.
func (a *DefaultAnonymizer) AnonymizeRefSegment(segment string) string {
	if s, ok := a.seeds[segment]; ok {
		return s
	}
	if a.refs == nil {
		a.refs = make(map[string]string)
	}
	if v, ok := a.refs[segment]; ok {
		return v
	}
	a.refCounter++
	v := fmt.Sprintf("r%d", a.refCounter)
	a.refs[segment] = v
	return v
}

// AnonymizeIdentity maps an author, committer, or tagger name/email pair
// consistently while honoring full `"Name <email>"`, name-only, or email-only
// seed overrides.
func (a *DefaultAnonymizer) AnonymizeIdentity(name, email string) (anonName, anonEmail string) {
	if len(a.seeds) > 0 {
		fullKey := "<" + email + ">"
		if name != "" {
			fullKey = name + " " + fullKey
		}
		if full, ok := a.seeds[fullKey]; ok {
			if sn, se, parsed := splitSeedIdentity(full); parsed {
				return sn, se
			}
		}
	}
	seedName, hasSeedName := a.seeds[name]
	seedEmail, hasSeedEmail := a.seeds[email]
	if hasSeedName && hasSeedEmail {
		return seedName, seedEmail
	}

	key := identPair{name: name, email: email}
	if a.idents == nil {
		a.idents = make(map[identPair]identPair)
	}
	mapped, ok := a.idents[key]
	if !ok {
		a.identCounter++
		mapped = identPair{
			name:  fmt.Sprintf("Contributor %d", a.identCounter),
			email: fmt.Sprintf("contributor-%d@example.invalid", a.identCounter),
		}
		if hasSeedName {
			mapped.name = seedName
		}
		if hasSeedEmail {
			mapped.email = seedEmail
		}
		a.idents[key] = mapped
	}
	return mapped.name, mapped.email
}

func splitSeedIdentity(s string) (name, email string, ok bool) {
	lt := strings.IndexByte(s, '<')
	if lt < 0 {
		return "", "", false
	}
	rel := strings.IndexByte(s[lt+1:], '>')
	if rel < 0 {
		return "", "", false
	}
	gt := lt + 1 + rel
	if gt != len(s)-1 {
		return "", "", false
	}
	return strings.TrimSpace(s[:lt]), s[lt+1 : gt], true
}

// AnonymizeBlob returns deterministic synthetic content for an emitted blob.
func (a *DefaultAnonymizer) AnonymizeBlob(id object.ID) []byte {
	if a.blobs == nil {
		a.blobs = make(map[object.ID]string)
	}
	if s, ok := a.blobs[id]; ok {
		return []byte(s)
	}
	a.blobCounter++
	s := fmt.Sprintf("blob-%d\n", a.blobCounter)
	a.blobs[id] = s
	return []byte(s)
}

// AnonymizeCommitMessage returns a synthetic commit message for an emitted commit.
func (a *DefaultAnonymizer) AnonymizeCommitMessage(_ []byte) []byte {
	a.commitMsgCounter++
	return fmt.Appendf(nil, "commit %d\n", a.commitMsgCounter)
}

// AnonymizeTagMessage maps a tag message consistently while honoring seed overrides.
func (a *DefaultAnonymizer) AnonymizeTagMessage(message []byte) []byte {
	orig := string(message)
	if s, ok := a.seeds[orig]; ok {
		return []byte(s)
	}
	if a.tagMsgs == nil {
		a.tagMsgs = make(map[string]string)
	}
	if v, ok := a.tagMsgs[orig]; ok {
		return []byte(v)
	}
	a.tagMsgCounter++
	v := fmt.Sprintf("tag %d\n", a.tagMsgCounter)
	a.tagMsgs[orig] = v
	return []byte(v)
}

// AnonymizeObjectID maps an object ID to a valid non-null synthetic ID of the
// same hash format, honoring valid format-matching seed overrides.
func (a *DefaultAnonymizer) AnonymizeObjectID(id object.ID) object.ID {
	if !id.IsSet() {
		return object.ID{}
	}
	if s, ok := a.seeds[id.String()]; ok {
		if parsed, err := object.ParseID(id.Format(), s); err == nil && !parsed.IsNull() {
			return parsed
		}
	}
	if a.oids == nil {
		a.oids = make(map[object.ID]object.ID)
	}
	if v, ok := a.oids[id]; ok {
		return v
	}
	a.oidCounter++
	var raw [object.SHA256RawSize]byte
	rawLen := id.Format().RawSize()
	binary.BigEndian.PutUint64(raw[rawLen-8:rawLen], a.oidCounter)
	mapped, _ := object.IDFromRawBytes(id.Format(), raw[:rawLen])
	a.oids[id] = mapped
	return mapped
}

const fallbackMalformedIdentity = "Unknown <unknown@example.invalid> 0 +0000"

func anonymizePathWith(anon Anonymizer, p string) (string, error) {
	if p == "" {
		return "", nil
	}
	parts := strings.Split(p, "/")
	for i, part := range parts {
		mapped := anon.AnonymizePathSegment(part)
		if mapped == "" || mapped == "." || mapped == ".." || strings.ContainsAny(mapped, "/\x00") {
			return "", &InvalidExportRequestError{
				Field:  "Anonymizer",
				Value:  mapped,
				Reason: "AnonymizePathSegment returned invalid path segment",
			}
		}
		parts[i] = mapped
	}
	return strings.Join(parts, "/"), nil
}

func anonymizeRefWith(anon Anonymizer, ref string) (string, error) {
	var prefix string
	rest := ref
	for _, pfx := range []string{"refs/heads/", "refs/tags/", "refs/remotes/", "refs/"} {
		if after, ok := strings.CutPrefix(ref, pfx); ok {
			prefix = pfx
			rest = after
			break
		}
	}
	if rest == "" {
		return prefix, nil
	}
	parts := strings.Split(rest, "/")
	for i, part := range parts {
		mapped := anon.AnonymizeRefSegment(part)
		if mapped == "" || strings.ContainsAny(mapped, "/ \t\r\n\x00") {
			return "", &InvalidExportRequestError{
				Field:  "Anonymizer",
				Value:  mapped,
				Reason: "AnonymizeRefSegment returned invalid reference component",
			}
		}
		parts[i] = mapped
	}
	out := prefix + strings.Join(parts, "/")
	if _, err := reference.NewName(out); err != nil {
		return "", &InvalidExportRequestError{
			Field:  "Anonymizer",
			Value:  out,
			Reason: fmt.Sprintf("anonymized reference name is invalid: %v", err),
		}
	}
	return out, nil
}

func anonymizeIdentLineWith(anon Anonymizer, roleLine string) (string, error) {
	sp := strings.IndexByte(roleLine, ' ')
	if sp < 0 {
		return roleLine + " " + fallbackMalformedIdentity, nil
	}
	rolePrefix := roleLine[:sp+1]
	body := roleLine[sp+1:]
	lt := strings.IndexByte(body, '<')
	gt := -1
	if lt >= 0 {
		if rel := strings.IndexByte(body[lt+1:], '>'); rel >= 0 {
			gt = lt + 1 + rel
		}
	}
	if lt < 0 || gt < 0 || gt+1 >= len(body) || body[gt+1] != ' ' {
		return rolePrefix + fallbackMalformedIdentity, nil
	}
	dateTail := body[gt+2:]
	if _, _, err := parseRawDate(dateTail, false); err != nil {
		return rolePrefix + fallbackMalformedIdentity, nil
	}
	name := strings.TrimSpace(body[:lt])
	email := body[lt+1 : gt]
	anonName, anonEmail := anon.AnonymizeIdentity(name, email)
	if strings.ContainsAny(anonName, "<>\r\n\x00") ||
		strings.HasSuffix(anonName, " ") ||
		strings.HasSuffix(anonName, "\t") ||
		strings.ContainsAny(anonEmail, "<>\r\n\x00") {
		return "", &InvalidExportRequestError{
			Field:  "Anonymizer",
			Reason: "AnonymizeIdentity returned invalid identity characters",
		}
	}
	if anonName == "" {
		return rolePrefix + "<" + anonEmail + "> " + dateTail, nil
	}
	return rolePrefix + anonName + " <" + anonEmail + "> " + dateTail, nil
}

func anonymizeOIDWith(anon Anonymizer, format object.Format, id object.ID) (string, error) {
	mapped := anon.AnonymizeObjectID(id)
	if !mapped.IsSet() || mapped.IsNull() || mapped.Format() != format {
		return "", &InvalidExportRequestError{
			Field:    "Anonymizer",
			ObjectID: id,
			Reason:   "AnonymizeObjectID returned absent, null, or wrong-format object ID",
		}
	}
	return mapped.String(), nil
}
