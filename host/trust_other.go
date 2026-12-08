//go:build !unix && !windows

package host

var hostPathOwnedByCurrentUser func(Environment, string) (bool, error)

func hostFileOwnerUID(string) (uint32, bool, error) {
	return 0, false, nil
}
