package transport_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestParseAddressURLSCPFileAndPlatformSyntax(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-carrier-url-forms",
		"REQ-carrier-scp",
		"REQ-carrier-scp-port",
		"REQ-carrier-local-colon",
		"REQ-carrier-ipv6",
		"REQ-carrier-url-path",
		"REQ-carrier-ssh-user",
		"REQ-carrier-file-path",
		"REQ-carrier-drive-path",
		"REQ-carrier-address-invalid",
		"REQ-carrier-invalid-first",
	)

	// 1. Standard URL schemes (`ssh://`, `git://`, `http://`, `https://`, `ftp://`, `ftps://`, `<name>::`).
	sshURL, err := transport.ParseAddressWithSyntax("ssh://git%40bot@[2001:db8::1]:2222/~alice/repo.git", transport.PathSyntaxPOSIX)
	if err != nil {
		t.Fatalf("ParseAddressWithSyntax(ssh://): %v", err)
	}
	if sshURL.Kind() != transport.AddressSSH || sshURL.User() != "git@bot" || sshURL.Host() != "2001:db8::1" || sshURL.Port() != 2222 || sshURL.Path() != "~alice/repo.git" {
		t.Fatalf("ssh:// parsed unexpectedly: %+v", sshURL)
	}
	if sshURL.WireHostPort() != "[2001:db8::1]:2222" {
		t.Fatalf("WireHostPort = %q, want [2001:db8::1]:2222", sshURL.WireHostPort())
	}

	sshRoot, err := transport.ParseAddressWithSyntax("ssh://example.com/srv/repo.git", transport.PathSyntaxPOSIX)
	if err != nil || sshRoot.Path() != "/srv/repo.git" {
		t.Fatalf("ssh:// leading slash preservation failed: (%+v, %v)", sshRoot, err)
	}

	gitTilde, err := transport.ParseAddressWithSyntax("git://example.com/~/repo.git", transport.PathSyntaxPOSIX)
	if err != nil || gitTilde.Path() != "~/repo.git" {
		t.Fatalf("git:// /~/ stripping failed: (%+v, %v)", gitTilde, err)
	}

	httpsQ, err := transport.ParseAddress("https://user:supersecret@example.com:8443/org/repo.git?ref=main")
	if err != nil || httpsQ.Kind() != transport.AddressHTTPS || !httpsQ.HasQuery() || httpsQ.Query() != "ref=main" || strings.Contains(httpsQ.Redacted(), "supersecret") || strings.Contains(httpsQ.String(), "supersecret") {
		t.Fatalf("https:// parsed unexpectedly: %+v, err=%v", httpsQ, err)
	}

	ftpAddr, err := transport.ParseAddress("ftps://ftp.example.com/pub/repo.git")
	if err != nil || ftpAddr.Kind() != transport.AddressFTPS || ftpAddr.PolicyScheme() != "ftps" {
		t.Fatalf("ftps:// parsed unexpectedly: %+v, err=%v", ftpAddr, err)
	}

	helperAddr, err := transport.ParseAddress("myhelper::https://custom.example.com/repo%20raw")
	if err != nil || helperAddr.Kind() != transport.AddressHelper || helperAddr.Helper() != "myhelper" || helperAddr.Opaque() != "https://custom.example.com/repo%20raw" {
		t.Fatalf("helper:: parsed unexpectedly: %+v, err=%v", helperAddr, err)
	}

	// 2. SCP forms (`[user@]host:path`, `[host:port]:path`, `[user@host:port]:path`, `[::1]:path`, scoped IPv6 `[fe80::1%eth0]:path`), literal user/path without percent-decoding!
	scpPlain, err := transport.ParseAddressWithSyntax("git%40raw@example.com:team/repo%20literal.git", transport.PathSyntaxPOSIX)
	if err != nil || !scpPlain.IsSCP() || scpPlain.Kind() != transport.AddressSSH || scpPlain.User() != "git%40raw" || scpPlain.Path() != "team/repo%20literal.git" {
		t.Fatalf("SCP plain parsed unexpectedly: %+v, err=%v", scpPlain, err)
	}

	scpPort, err := transport.ParseAddressWithSyntax("[deploy@example.com:2200]:srv/repo.git", transport.PathSyntaxPOSIX)
	if err != nil || !scpPort.IsSCP() || scpPort.User() != "deploy" || scpPort.Host() != "example.com" || !scpPort.HasPort() || scpPort.Port() != 2200 || scpPort.Path() != "srv/repo.git" {
		t.Fatalf("SCP [user@host:port]:path parsed unexpectedly: %+v, err=%v", scpPort, err)
	}

	scpV6, err := transport.ParseAddressWithSyntax("[2001:db8::42]:repo.git", transport.PathSyntaxPOSIX)
	if err != nil || !scpV6.IsSCP() || scpV6.Host() != "2001:db8::42" || scpV6.HasPort() || scpV6.Path() != "repo.git" {
		t.Fatalf("SCP [ipv6]:path parsed unexpectedly: %+v, err=%v", scpV6, err)
	}

	for _, scopedSCP := range []string{"[fe80::1%eth0]:repo.git", "git@[fe80::1%eth0]:repo.git"} {
		scpZone, zErr := transport.ParseAddressWithSyntax(scopedSCP, transport.PathSyntaxPOSIX)
		if zErr != nil || !scpZone.IsSCP() || scpZone.Kind() != transport.AddressSSH || scpZone.Host() != "fe80::1%eth0" || scpZone.Path() != "repo.git" {
			t.Fatalf("scoped IPv6 SCP %q parsed unexpectedly: (%+v, %v)", scopedSCP, scpZone, zErr)
		}
	}

	// 3. Slash before colon (`./foo:bar` and `[dir/sub]:file`) -> local path without URL decoding (`REQ-carrier-local-colon`, `REQ-carrier-scp`).
	localColon, err := transport.ParseAddressWithSyntax("./foo%20dir:bar", transport.PathSyntaxPOSIX)
	if err != nil || localColon.Kind() != transport.AddressLocal || localColon.Path() != "./foo%20dir:bar" || localColon.PolicyScheme() != "file" {
		t.Fatalf("./foo:bar must remain undecoded local path: %+v, err=%v", localColon, err)
	}
	bracketSlashLocal, err := transport.ParseAddressWithSyntax("[dir/sub]:file", transport.PathSyntaxPOSIX)
	if err != nil || bracketSlashLocal.Kind() != transport.AddressLocal || bracketSlashLocal.Path() != "[dir/sub]:file" {
		t.Fatalf("[dir/sub]:file must parse as AddressLocal when '/' precedes ':', got (%+v, %v)", bracketSlashLocal, err)
	}

	// 4. Platform-sensitive drive & UNC paths and `file://` URLs (`REQ-carrier-file-path`, `REQ-carrier-drive-path`).
	winDriveOnWin, err := transport.ParseAddressWithSyntax(`C:\repos\my%20repo`, transport.PathSyntaxWindows)
	if err != nil || winDriveOnWin.Kind() != transport.AddressLocal || winDriveOnWin.Path() != `C:\repos\my%20repo` {
		t.Fatalf("C:\\ path on Windows must be local: %+v, err=%v", winDriveOnWin, err)
	}
	winDriveOnPOSIX, err := transport.ParseAddressWithSyntax(`C:repo.git`, transport.PathSyntaxPOSIX)
	if err != nil || winDriveOnPOSIX.Kind() != transport.AddressSSH || !winDriveOnPOSIX.IsSCP() || winDriveOnPOSIX.Host() != "C" {
		t.Fatalf("C:repo.git on POSIX must be SCP SSH, got %+v, err=%v", winDriveOnPOSIX, err)
	}

	filePOSIX, err := transport.ParseAddressWithSyntax("file://ignoredhost/srv/my%20repo.git", transport.PathSyntaxPOSIX)
	if err != nil || filePOSIX.Kind() != transport.AddressFile || filePOSIX.Path() != "/srv/my repo.git" {
		t.Fatalf("file:// on POSIX must percent-decode once and ignore host: %+v, err=%v", filePOSIX, err)
	}
	fileWinShare, err := transport.ParseAddressWithSyntax("file://fileserver/share/my%20repo.git", transport.PathSyntaxWindows)
	if err != nil || fileWinShare.Kind() != transport.AddressFile || fileWinShare.Path() != `//fileserver/share/my repo.git` {
		t.Fatalf("file://host/share on Windows must retain UNC share root: %+v, err=%v", fileWinShare, err)
	}

	// 5. Invalid addresses (including non-IPv6 bracketed URL authorities) fail with ErrCarrierFailure (`REQ-carrier-address-invalid`, `REQ-carrier-ipv6`).
	for _, bad := range []string{
		"",
		"https:///missing-host.git",
		"ssh://example.com:99999/repo.git",
		"ssh://[unclosed/repo.git",
		"ssh://[example.com:2222]/repo.git",
		"http://[example.com]/repo.git",
		"git://example.com/\x00evil",
		"host:",
	} {
		if _, err := transport.ParseAddressWithSyntax(bad, transport.PathSyntaxPOSIX); !errors.Is(err, transport.ErrCarrierFailure) {
			t.Fatalf("expected ErrCarrierFailure for %q, got %v", bad, err)
		}
	}

	rapid.Check(t, func(rt *rapid.T) {
		host := rapid.StringMatching(`[a-z][a-z0-9-]{1,12}\.example\.com`).Draw(rt, "host")
		repo := rapid.StringMatching(`[a-z0-9_-]{1,12}\.git`).Draw(rt, "repo")
		scp := host + ":" + repo
		parsed, pErr := transport.ParseAddressWithSyntax(scp, transport.PathSyntaxPOSIX)
		if pErr != nil || parsed.Kind() != transport.AddressSSH || !parsed.IsSCP() || parsed.Host() != host || parsed.Path() != repo {
			rt.Fatalf("SCP rapid parse (%q) = (%+v, %v)", scp, parsed, pErr)
		}
	})
}

func TestAddressParseURLForCustomSchemesAndSecretRedaction(t *testing.T) {
	t.Parallel()

	wssAddr := transport.MustParseAddress("wss://alice:topsecret@git.example.com:8443/org/repo.git?tok=1")
	if wssAddr.Kind() != transport.AddressHelperScheme || wssAddr.Scheme() != "wss" {
		t.Fatalf("wssAddr Kind=%v Scheme=%q", wssAddr.Kind(), wssAddr.Scheme())
	}
	u, err := wssAddr.ParseURL()
	if err != nil {
		t.Fatalf("wssAddr.ParseURL: %v", err)
	}
	if u.Scheme != "wss" || u.Hostname() != "git.example.com" || u.Port() != "8443" || u.Path != "/org/repo.git" || u.RawQuery != "tok=1" || u.User.Username() != "alice" {
		t.Fatalf("unexpected ParseURL fields: %+v", u)
	}

	// Malformed custom URL containing embedded credentials must redact secrets from the returned error!
	badCustom := transport.MustParseAddress("wss://alice:supersecret99@git.example.com:badport/org/repo.git")
	_, err = badCustom.ParseURL()
	if !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("badCustom.ParseURL err = %v, want ErrCarrierFailure", err)
	}
	if strings.Contains(err.Error(), "supersecret99") {
		t.Fatalf("ParseURL leaked embedded password in error: %v", err)
	}

	// Zero address and local filesystem path fail ParseURL with ErrCarrierFailure.
	if _, err := (transport.Address{}).ParseURL(); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("zero Address.ParseURL err = %v, want ErrCarrierFailure", err)
	}
	localAddr, err := transport.ParseAddressWithSyntax("/srv/git/repo.git", transport.PathSyntaxPOSIX)
	if err != nil {
		t.Fatalf("ParseAddressWithSyntax(local): %v", err)
	}
	if _, err := localAddr.ParseURL(); !errors.Is(err, transport.ErrCarrierFailure) {
		t.Fatalf("local Address.ParseURL err = %v, want ErrCarrierFailure", err)
	}
}
