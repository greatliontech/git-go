package host

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/greatliontech/git-go/credential"
)

// DefaultKerberosConfigPath is the fallback Kerberos configuration file path
// when `KRB5_CONFIG` is unset or does not exist on disk.
const DefaultKerberosConfigPath = "/etc/krb5.conf"

// KerberosSettings holds the host-resolved Kerberos configuration file path,
// file credential cache path, and pre-authentication FAST flag passed to a
// caller-supplied SPNEGO token provider.
type KerberosSettings struct {
	ConfigPath   string
	CCachePath   string
	HasCCache    bool
	FASTDisabled bool
}

// ResolveKerberosSettings resolves Kerberos configuration and credential cache
// paths from e without reading ambient OS state directly:
//   - `ConfigPath` uses `KRB5_CONFIG` when non-empty and `e.StatOptional`
//     reports that the path exists; otherwise `/etc/krb5.conf`.
//   - `CCachePath` uses `KRB5CCNAME` only when its value carries the `"FILE:"`
//     prefix (stripping `"FILE:"`), and otherwise `/tmp/krb5cc_<uid>` when
//     `e.EffectiveUID` is known.
//   - `FASTDisabled` is always true.
func ResolveKerberosSettings(ctx context.Context, e Environment) (KerberosSettings, error) {
	if ctx == nil {
		panic("host: nil context.Context in ResolveKerberosSettings is misuse")
	}
	if err := ctx.Err(); err != nil {
		return KerberosSettings{}, err
	}

	cfgPath := DefaultKerberosConfigPath
	if rawCfg := e.Getenv("KRB5_CONFIG"); rawCfg != "" {
		exists, err := e.StatOptional(ctx, rawCfg)
		if err != nil {
			return KerberosSettings{}, err
		}
		if exists {
			cfgPath = rawCfg
		}
	}

	var ccachePath string
	var hasCCache bool
	if rawCC, ok := e.LookupEnv("KRB5CCNAME"); ok && strings.HasPrefix(rawCC, "FILE:") {
		trimmed := strings.TrimPrefix(rawCC, "FILE:")
		if trimmed != "" {
			ccachePath = trimmed
			hasCCache = true
		}
	} else if uid, ok := e.EffectiveUID(); ok {
		ccachePath = fmt.Sprintf("/tmp/krb5cc_%d", uid)
		hasCCache = true
	}

	return KerberosSettings{
		ConfigPath:   cfgPath,
		CCachePath:   ccachePath,
		HasCCache:    hasCCache,
		FASTDisabled: true,
	}, nil
}

// AddressLookup performs forward host-to-address and reverse address-to-PTR
// lookups for compatibility Kerberos SPN canonicalization without hardcoding
// ambient DNS inside unit tests.
type AddressLookup interface {
	LookupHostAddrs(ctx context.Context, host string) ([]string, error)
	LookupAddrNames(ctx context.Context, addr string) ([]string, error)
}

type netAddressLookup struct{}

func (netAddressLookup) LookupHostAddrs(ctx context.Context, host string) ([]string, error) {
	return net.DefaultResolver.LookupHost(ctx, host)
}

func (netAddressLookup) LookupAddrNames(ctx context.Context, addr string) ([]string, error) {
	return net.DefaultResolver.LookupAddr(ctx, addr)
}

// DefaultAddressLookup returns an [AddressLookup] backed by
// [net.DefaultResolver].
func DefaultAddressLookup() AddressLookup {
	return netAddressLookup{}
}

type passthroughAddressLookup struct{}

func (passthroughAddressLookup) LookupHostAddrs(_ context.Context, _ string) ([]string, error) {
	return nil, nil
}

func (passthroughAddressLookup) LookupAddrNames(_ context.Context, _ string) ([]string, error) {
	return nil, nil
}

// PassthroughAddressLookup returns an [AddressLookup] whose lookups
// succeed with zero entries so [ResolveNegotiateSPNHost] retains the original
// hostname without network DNS queries.
func PassthroughAddressLookup() AddressLookup {
	return passthroughAddressLookup{}
}

// ResolveNegotiateSPNHost resolves the Kerberos service-principal hostname for
// HTTP Negotiate (`HTTP/<host>`) by forward-resolving rawHost (or
// `dest.Hostname` when rawHost is empty) to addresses and reverse-resolving the
// first returned address, stripping trailing dots from the first returned
// hostname, retaining the original hostname when a successful lookup returns no
// entries, and reporting lookup failures as [*credential.SourceFailedError]
// rather than silently substituting another host.
func ResolveNegotiateSPNHost(
	ctx context.Context,
	dest credential.Destination,
	rawHost string,
	lookup AddressLookup,
) (string, error) {
	if ctx == nil {
		panic("host: nil context.Context in ResolveNegotiateSPNHost is misuse")
	}
	host := strings.TrimSpace(rawHost)
	if host == "" && !dest.IsZero() {
		host = dest.Hostname()
	}
	if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") && len(host) > 2 {
		host = host[1 : len(host)-1]
	}
	if host == "" {
		return "", &credential.SourceFailedError{
			Destination: dest,
			Phase:       credential.PhaseGet,
			Source:      "negotiate-spn",
			Reason:      "empty Negotiate SPN hostname",
		}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if lookup == nil {
		return "", &credential.SourceFailedError{
			Destination: dest,
			Phase:       credential.PhaseGet,
			Source:      "negotiate-spn",
			Reason:      "no AddressLookup configured for Negotiate SPN resolution",
		}
	}

	origClean := strings.TrimRight(host, ".")
	if origClean == "" {
		origClean = host
	}

	addrs, err := lookup.LookupHostAddrs(ctx, host)
	if err != nil {
		if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return "", ctx.Err()
		}
		return "", &credential.SourceFailedError{
			Destination: dest,
			Phase:       credential.PhaseGet,
			Source:      "negotiate-spn",
			Cause:       credential.RedactError(err),
		}
	}
	if len(addrs) == 0 || addrs[0] == "" {
		return origClean, nil
	}

	names, err := lookup.LookupAddrNames(ctx, addrs[0])
	if err != nil {
		if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return "", ctx.Err()
		}
		return "", &credential.SourceFailedError{
			Destination: dest,
			Phase:       credential.PhaseGet,
			Source:      "negotiate-spn",
			Cause:       credential.RedactError(err),
		}
	}
	if len(names) == 0 {
		return origClean, nil
	}
	canon := strings.TrimRight(names[0], ".")
	if canon == "" {
		return origClean, nil
	}
	return canon, nil
}
