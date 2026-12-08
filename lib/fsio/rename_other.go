//go:build unix && !linux && !darwin

package fsio

func tryKernelRenameExclusive(_, _ string) (bool, error) {
	return false, nil
}
