package repository

import (
	"fmt"

	"github.com/greatliontech/git-go/object"
)

// ValidateObjectFormatPair validates that storageFormat and compatFormat are
// both valid, distinct [object.Format] algorithms, returning
// [*UnsupportedFormatError] on any violation.
func ValidateObjectFormatPair(storageFormat, compatFormat object.Format) error {
	if !storageFormat.Valid() {
		return &UnsupportedFormatError{
			Reason: fmt.Sprintf("invalid storage object format %q", storageFormat),
		}
	}
	if !compatFormat.Valid() {
		return &UnsupportedFormatError{
			Reason: fmt.Sprintf("invalid compatibility object format %q", compatFormat),
		}
	}
	if compatFormat == storageFormat {
		return &UnsupportedFormatError{
			Reason: fmt.Sprintf("compatibility object format %q must be distinct from storage object format %q", compatFormat, storageFormat),
		}
	}
	return nil
}
