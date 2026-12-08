package file

import (
	"context"
	"errors"
	"strings"

	"github.com/greatliontech/git-go/config"
	"github.com/greatliontech/git-go/object"
)

// BlobSourceResolver resolves a revision expression to an object kind and raw bytes.
type BlobSourceResolver func(ctx context.Context, revExpr string) (object.Kind, []byte, error)

// LoadBlobSource reads and parses a configuration source from a blob named by
// revExpr.
func LoadBlobSource(
	ctx context.Context,
	scope config.Scope,
	revExpr string,
	resolve BlobSourceResolver,
) (config.Source, error) {
	if ctx == nil {
		panic("config/file: nil context.Context in LoadBlobSource is misuse")
	}
	if err := ctx.Err(); err != nil {
		return config.Source{}, err
	}
	if strings.TrimSpace(revExpr) == "" {
		return config.Source{}, &config.SyntaxError{
			Origin: config.Origin{Scope: scope, Kind: config.OriginKindBlob, Name: revExpr},
			Detail: "empty blob revision expression",
		}
	}
	if resolve == nil {
		return config.Source{}, &config.StorageFailureError{
			Path: revExpr,
			Op:   "read-blob",
			Err:  errors.New("nil BlobSourceResolver"),
		}
	}
	kind, data, err := resolve(ctx, revExpr)
	if err != nil {
		return config.Source{}, err
	}
	if kind != object.KindBlob {
		return config.Source{}, &object.UnexpectedObjectTypeError{
			Expected: object.KindBlob,
			Actual:   kind,
		}
	}
	return config.Parse(data, config.Origin{
		Scope: scope,
		Kind:  config.OriginKindBlob,
		Name:  revExpr,
	})
}
