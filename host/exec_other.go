//go:build !unix

package host

func isTextFileBusy(error) bool {
	return false
}
