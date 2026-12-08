package pathspec

import (
	"context"
	"errors"
	"fmt"

	"github.com/greatliontech/git-go/rules/attr"
)

// AttrPredicate specifies one attribute requirement in a pathspec item.
type AttrPredicate struct {
	Name  string
	Mode  attr.Mode
	Value string
}

// Validate checks that p has a valid Git attribute name and mode/value
// combination.
func (p AttrPredicate) Validate() error {
	if !attr.IsValidName(p.Name) {
		return &InvalidPathspecError{
			Item:   p.Name,
			Value:  p.Name,
			Detail: fmt.Sprintf("invalid attribute name %q", p.Name),
		}
	}
	switch p.Mode {
	case attr.Unspecified, attr.Set, attr.Unset:
		if p.Value != "" {
			return &InvalidPathspecError{
				Item:   p.Name,
				Value:  p.Value,
				Detail: fmt.Sprintf("attribute mode %s must not carry a value", p.Mode),
			}
		}
	case attr.Value:
		if err := ValidateAttrValue(p.Value); err != nil {
			var inv *InvalidPathspecError
			if errors.As(err, &inv) {
				inv.Item = p.Name + "=" + p.Value
				inv.Value = p.Value
			}
			return err
		}
	default:
		return &InvalidPathspecError{
			Item:   p.Name,
			Value:  p.Mode.String(),
			Detail: fmt.Sprintf("unknown attribute match mode %d", uint8(p.Mode)),
		}
	}
	return nil
}

// Matches reports whether state satisfies p.
func (p AttrPredicate) Matches(state attr.State) bool {
	if state.Mode() != p.Mode {
		return false
	}
	if p.Mode == attr.Value {
		return state.Value() == p.Value
	}
	return true
}

// ValidateAttrValue checks that every byte in val is permitted in a Git
// pathspec attribute value (ASCII [-,A-Za-z0-9_]), failing with
// [*InvalidPathspecError] otherwise.
func ValidateAttrValue(val string) error {
	for i := 0; i < len(val); i++ {
		if !isValidAttrValueByte(val[i]) {
			return &InvalidPathspecError{
				Item:   val,
				Value:  val,
				Detail: fmt.Sprintf("disallowed character %q in attribute value", val[i]),
			}
		}
	}
	return nil
}

func isValidAttrValueByte(c byte) bool {
	return (c >= 'a' && c <= 'z') ||
		(c >= 'A' && c <= 'Z') ||
		(c >= '0' && c <= '9') ||
		c == ',' || c == '-' || c == '_'
}

func evalAttrPredicates(
	ctx context.Context,
	reader attr.Reader,
	path string,
	preds []AttrPredicate,
) (bool, error) {
	if len(preds) == 0 {
		return true, nil
	}
	if reader == nil {
		return false, &attr.UnavailableError{
			Path:   path,
			Attr:   preds[0].Name,
			Detail: "attribute predicates require a supplied attr.Reader",
		}
	}
	names := make([]string, len(preds))
	for i := range preds {
		names[i] = preds[i].Name
	}
	states, err := attr.Check(ctx, reader, path, names...)
	if err != nil {
		return false, err
	}
	for i, pred := range preds {
		if !pred.Matches(states[i]) {
			return false, nil
		}
	}
	return true, nil
}
