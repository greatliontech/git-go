//go:build windows

package host

import (
	"path/filepath"
	"strings"

	"github.com/greatliontech/git-go/lib/fsio"
	"golang.org/x/sys/windows"
)

var hostPathOwnedByCurrentUser = windowsPathOwnedByCurrentUser

func hostFileOwnerUID(string) (uint32, bool, error) {
	return 0, false, nil
}

func winTrustLongPath(p string) string {
	if p == "" || strings.HasPrefix(p, `\\?\`) || strings.HasPrefix(p, `\\.\`) {
		return p
	}
	norm := filepath.Clean(strings.ReplaceAll(p, "/", `\`))
	if len(norm) < 248 {
		return norm
	}
	if strings.HasPrefix(norm, `\\`) {
		return `\\?\UNC\` + norm[2:]
	}
	if len(norm) >= 3 && norm[1] == ':' && norm[2] == '\\' {
		return `\\?\` + norm
	}
	return norm
}

func windowsPathOwnedByCurrentUser(env Environment, path string) (bool, error) {
	if path == "" {
		return true, nil
	}
	expPath := fsio.ExpandShortPath(path)
	if home, ok := env.HomeDir(); ok && home != "" {
		if strings.EqualFold(filepath.Clean(path), filepath.Clean(home)) ||
			strings.EqualFold(expPath, fsio.ExpandShortPath(home)) {
			return true, nil
		}
	}
	if realHome, ok := env.RealHomeDir(); ok && realHome != "" {
		if strings.EqualFold(expPath, fsio.ExpandShortPath(realHome)) {
			return true, nil
		}
	}

	pathp, err := windows.UTF16PtrFromString(winTrustLongPath(path))
	if err != nil {
		return false, nil
	}
	share := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	flags := uint32(windows.FILE_FLAG_BACKUP_SEMANTICS | windows.FILE_FLAG_OPEN_REPARSE_POINT)
	h, err := windows.CreateFile(pathp, windows.READ_CONTROL, share, nil, windows.OPEN_EXISTING, flags, 0)
	if err != nil {
		return false, nil
	}
	defer func() { _ = windows.CloseHandle(h) }()

	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION)
	if err != nil || sd == nil {
		return false, nil
	}
	ownerSID, _, err := sd.Owner()
	if err != nil || ownerSID == nil || !ownerSID.IsValid() {
		return false, nil
	}

	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_QUERY, &tok); err != nil {
		return false, nil
	}
	defer func() { _ = tok.Close() }()

	if tokUser, uErr := tok.GetTokenUser(); uErr == nil && tokUser != nil && tokUser.User.Sid != nil && tokUser.User.Sid.IsValid() {
		if windows.EqualSid(ownerSID, tokUser.User.Sid) {
			return true, nil
		}
	}

	adminSID, err := windows.CreateWellKnownSid(windows.WinBuiltinAdministratorsSid)
	if err == nil && adminSID != nil && windows.EqualSid(ownerSID, adminSID) {
		if member, mErr := windows.Token(0).IsMember(adminSID); mErr == nil && member {
			return true, nil
		}
		if linked, lErr := tok.GetLinkedToken(); lErr == nil && linked != 0 {
			defer func() { _ = linked.Close() }()
			if member, mErr := linked.IsMember(adminSID); mErr == nil && member {
				return true, nil
			}
			var impTok windows.Token
			if dErr := windows.DuplicateTokenEx(
				linked,
				windows.TOKEN_QUERY,
				nil,
				windows.SecurityIdentification,
				windows.TokenImpersonation,
				&impTok,
			); dErr == nil && impTok != 0 {
				defer func() { _ = impTok.Close() }()
				if member, mErr := impTok.IsMember(adminSID); mErr == nil && member {
					return true, nil
				}
			}
		}
	}

	return false, nil
}
