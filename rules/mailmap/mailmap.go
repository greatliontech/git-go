// Package mailmap parses mailmap byte streams, assembles immutable ordered
// identity-mapping rule sets from explicit workspace, object-tree, blob, file,
// and in-memory sources, and resolves canonical author, committer, and tagger
// name/email pairs without mutating stored objects or ambient state.
package mailmap

import (
	"slices"

	"github.com/greatliontech/git-go/object"
)

// Identity holds a resolved canonical name and email pair.
type Identity struct {
	Name  string
	Email string
}

// IdentityMapper maps an original (name, email) pair to its canonical
// [Identity].
type IdentityMapper interface {
	MapIdentity(name, email string) Identity
}

// IdentityMapperFunc adapts an ordinary function to [IdentityMapper]. A nil
// IdentityMapperFunc returns the original (name, email) pair unchanged.
type IdentityMapperFunc func(name, email string) Identity

// MapIdentity invokes f(name, email), returning the original (name, email)
// pair unchanged when f is nil.
func (f IdentityMapperFunc) MapIdentity(name, email string) Identity {
	if f == nil {
		return Identity{Name: name, Email: email}
	}
	return f(name, email)
}

type resolvedFields struct {
	newName     string
	hasNewName  bool
	newEmail    string
	hasNewEmail bool
}

type emailBucket struct {
	simple   resolvedFields
	specific map[string]resolvedFields
}

// Mailmap is an immutable assembled identity-mapping rule set. A nil *Mailmap
// acts as an empty rule set that returns every identity unchanged.
type Mailmap struct {
	entries []Entry
	byEmail map[string]emailBucket
}

var (
	_ IdentityMapper = (*Mailmap)(nil)
	_ IdentityMapper = (IdentityMapperFunc)(nil)
)

// NewFromEntries constructs an immutable [Mailmap] from entries in slice order.
func NewFromEntries(entries []Entry) *Mailmap {
	if len(entries) == 0 {
		return &Mailmap{}
	}
	cloned := slices.Clone(entries)
	byEmail := make(map[string]emailBucket, len(cloned))
	for _, e := range cloned {
		emailKey := foldASCII(e.OldEmail)
		b := byEmail[emailKey]
		if !e.HasOldName {
			if e.HasNewName {
				b.simple.newName = e.NewName
				b.simple.hasNewName = true
			}
			if e.HasNewEmail {
				b.simple.newEmail = e.NewEmail
				b.simple.hasNewEmail = true
			}
		} else {
			if b.specific == nil {
				b.specific = make(map[string]resolvedFields)
			}
			b.specific[foldASCII(e.OldName)] = resolvedFields{
				newName:     e.NewName,
				hasNewName:  e.HasNewName,
				newEmail:    e.NewEmail,
				hasNewEmail: e.HasNewEmail,
			}
		}
		byEmail[emailKey] = b
	}
	return &Mailmap{
		entries: cloned,
		byEmail: byEmail,
	}
}

// Entries returns a defensive copy of the admitted entries in source and entry
// order.
func (m *Mailmap) Entries() []Entry {
	if m == nil || len(m.entries) == 0 {
		return nil
	}
	return slices.Clone(m.entries)
}

// Len reports the number of admitted entries in m.
func (m *Mailmap) Len() int {
	if m == nil {
		return 0
	}
	return len(m.entries)
}

// MapIdentity performs a single non-transitive lookup for (name, email),
// matching email and optional old name case-insensitively for ASCII letters
// only, preferring a matching name+email rule over an email-only rule, and
// retaining any unmapped field verbatim.
func (m *Mailmap) MapIdentity(name, email string) Identity {
	if m == nil || len(m.byEmail) == 0 {
		return Identity{Name: name, Email: email}
	}
	b, ok := m.byEmail[foldASCII(email)]
	if !ok {
		return Identity{Name: name, Email: email}
	}
	chosen := b.simple
	if len(b.specific) > 0 {
		if spec, hasSpec := b.specific[foldASCII(name)]; hasSpec {
			chosen = spec
		}
	}
	out := Identity{Name: name, Email: email}
	if chosen.hasNewName {
		out.Name = chosen.newName
	}
	if chosen.hasNewEmail {
		out.Email = chosen.newEmail
	}
	return out
}

// MapObjectIdentity returns a copy of id with Name and Email mapped via
// [Mailmap.MapIdentity] and When preserved verbatim.
func (m *Mailmap) MapObjectIdentity(id object.Identity) object.Identity {
	mapped := m.MapIdentity(id.Name, id.Email)
	return object.Identity{
		Name:  mapped.Name,
		Email: mapped.Email,
		When:  id.When,
	}
}

func foldASCII(s string) string {
	for i := 0; i < len(s); i++ {
		if s[i] >= 'A' && s[i] <= 'Z' {
			b := []byte(s)
			for ; i < len(b); i++ {
				if b[i] >= 'A' && b[i] <= 'Z' {
					b[i] += 'a' - 'A'
				}
			}
			return string(b)
		}
	}
	return s
}
