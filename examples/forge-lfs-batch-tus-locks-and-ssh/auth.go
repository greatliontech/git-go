package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/greatliontech/git-go/lfs"
	lfshttp "github.com/greatliontech/git-go/lfs/http"
	lfsssh "github.com/greatliontech/git-go/lfs/ssh"
	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/transport"
)

// lfsAuth centralizes repository authorization and HMAC-signed action tokens shared
// across the HTTP Batch/tus/Lock endpoints and SSH LFS servers.
type lfsAuth struct {
	repoID        lfs.RepositoryID
	aliceID       lfs.PrincipalID
	hmacKey       []byte
	publicBaseURL string
}

func newLFSAuth(repoID lfs.RepositoryID, aliceID lfs.PrincipalID, hmacKey []byte) *lfsAuth {
	return &lfsAuth{
		repoID:  repoID,
		aliceID: aliceID,
		hmacKey: hmacKey,
	}
}

// signActionToken binds a transfer token to one repository, principal, operation,
// object pair, and expiry so object transfer endpoints stay stateless.
func (a *lfsAuth) signActionToken(
	repo lfs.RepositoryID,
	principal lfs.PrincipalID,
	op lfs.TransferOperation,
	pair lfs.PayloadPair,
	expUnix int64,
) string {
	msg := fmt.Sprintf("%s|%s|%s|%s|%d|%d", repo, principal, op, pair.OID.Hex(), pair.Size, expUnix)
	mac := hmac.New(sha256.New, a.hmacKey)
	_, _ = mac.Write([]byte(msg))
	return fmt.Sprintf("presigned|%s|%s|%s|%s|%d|%d|%s",
		repo, principal, op, pair.OID.Hex(), pair.Size, expUnix, hex.EncodeToString(mac.Sum(nil)))
}

func (a *lfsAuth) parseAndVerifyActionToken(
	tok string,
	now time.Time,
) (lfs.RepositoryID, lfs.PrincipalID, lfs.TransferOperation, lfs.PayloadPair, error) {
	parts := strings.Split(tok, "|")
	if len(parts) != 8 || parts[0] != "presigned" {
		return "", "", "", lfs.PayloadPair{}, errors.New("malformed presigned token")
	}
	repo := lfs.NewRepositoryID(parts[1])
	principal := lfs.NewPrincipalID(parts[2])
	op := lfs.TransferOperation(parts[3])
	oid, err := lfs.ParseOID(parts[4])
	if err != nil {
		return "", "", "", lfs.PayloadPair{}, err
	}
	sz, err := strconv.ParseInt(parts[5], 10, 64)
	if err != nil {
		return "", "", "", lfs.PayloadPair{}, err
	}
	expUnix, err := strconv.ParseInt(parts[6], 10, 64)
	if err != nil {
		return "", "", "", lfs.PayloadPair{}, err
	}
	if !now.IsZero() && now.Unix() > expUnix {
		return "", "", "", lfs.PayloadPair{}, errors.New("expired presigned token")
	}
	pair := lfs.PayloadPair{OID: oid, Size: sz}
	expected := a.signActionToken(repo, principal, op, pair, expUnix)
	if subtle.ConstantTimeCompare([]byte(tok), []byte(expected)) != 1 {
		return "", "", "", lfs.PayloadPair{}, errors.New("invalid presigned HMAC")
	}
	return repo, principal, op, pair, nil
}

// httpAuthenticator accepts either a hybrid Bearer token minted over SSH or a
// presigned object action token, returning an LFS-Authenticate challenge otherwise.
func (a *lfsAuth) httpAuthenticator() lfshttp.RequestAuthenticator {
	return lfshttp.RequestAuthenticatorFunc(func(r *http.Request) (lfshttp.AuthOutcome, error) {
		authHdr := strings.TrimSpace(r.Header.Get("Authorization"))
		if strings.HasPrefix(authHdr, "Bearer hybrid-user-alice") {
			return lfshttp.AuthOutcome{
				Allowed: true,
				Identity: lfshttp.RequestIdentity{
					Repo:          a.repoID,
					Principal:     a.aliceID,
					PrincipalName: "Alice Developer",
					BaseURL:       a.publicBaseURL,
				},
			}, nil
		}
		if strings.HasPrefix(authHdr, "Bearer presigned|") {
			tok := strings.TrimPrefix(authHdr, "Bearer ")
			tRepo, tPrin, _, _, err := a.parseAndVerifyActionToken(tok, time.Now().UTC())
			if err != nil {
				return lfshttp.AuthOutcome{StatusCode: http.StatusForbidden, Message: "Invalid action token"}, nil
			}
			return lfshttp.AuthOutcome{
				Allowed: true,
				Identity: lfshttp.RequestIdentity{
					Repo:          tRepo,
					Principal:     tPrin,
					PrincipalName: "Alice Developer",
					BaseURL:       a.publicBaseURL,
				},
			}, nil
		}
		return lfshttp.AuthOutcome{
			StatusCode: http.StatusUnauthorized,
			Message:    "Authentication required",
			ChallengeHeaders: map[string][]string{
				"LFS-Authenticate": {`Basic realm="Forge LFS"`},
			},
		}, nil
	})
}

func (a *lfsAuth) serverAuthorizer() lfs.ServerAuthorizer {
	return lfs.ServerAuthorizerFunc(func(_ context.Context, req lfs.ServerAuthRequest) (bool, error) {
		return req.Repo == a.repoID && req.Principal == a.aliceID, nil
	})
}

func (a *lfsAuth) lockAuthorizer() lfs.LockAuthorizer {
	return lfs.LockAuthorizerFunc(func(_ context.Context, req lfs.LockAuthRequest) (bool, error) {
		return req.Repo == a.repoID && req.Principal == a.aliceID, nil
	})
}

// httpActionMinter produces presigned download, upload (basic or tus), and verify
// URLs returned in HTTP Batch API responses.
func (a *lfsAuth) httpActionMinter() lfshttp.ActionMinter {
	return lfshttp.ActionMinterFunc(func(_ context.Context, req lfshttp.ActionMintRequest) (lfshttp.ActionMintResult, error) {
		expUnix := req.Now.Add(req.MaxTTL).Unix()
		ttlSec := opt.Of(int64(req.MaxTTL / time.Second))
		base := strings.TrimRight(req.BaseEndpoint, "/")
		objHref := fmt.Sprintf("%s/objects/%s/%d", base, req.Pair.OID.Hex(), req.Pair.Size)

		if req.Operation == lfs.TransferDownload {
			dlTok := a.signActionToken(req.Repo, req.Principal, lfs.TransferDownload, req.Pair, expUnix)
			return lfshttp.ActionMintResult{
				Authenticated: opt.ToggleOf(true),
				Download: lfshttp.NewMintedAction(lfshttp.MintedActionSpec{
					Href:      objHref,
					Header:    map[string]string{"Authorization": "Bearer " + dlTok},
					ExpiresIn: ttlSec,
				}),
			}, nil
		}

		// Point tus uploads at the /tus/ route while basic uploads target /objects/.
		upHref := objHref
		if req.Adapter == "tus" {
			upHref = fmt.Sprintf("%s/tus/%s/%d", base, req.Pair.OID.Hex(), req.Pair.Size)
		}
		upTok := a.signActionToken(req.Repo, req.Principal, lfs.TransferUpload, req.Pair, expUnix)
		verTok := a.signActionToken(req.Repo, req.Principal, lfs.TransferVerify, req.Pair, expUnix)
		return lfshttp.ActionMintResult{
			Authenticated: opt.ToggleOf(true),
			Upload: lfshttp.NewMintedAction(lfshttp.MintedActionSpec{
				Href:      upHref,
				Header:    map[string]string{"Authorization": "Bearer " + upTok},
				ExpiresIn: ttlSec,
			}),
			Verify: lfshttp.NewMintedAction(lfshttp.MintedActionSpec{
				Href:      base + "/verify",
				Header:    map[string]string{"Authorization": "Bearer " + verTok},
				ExpiresIn: ttlSec,
			}),
		}, nil
	})
}

func (a *lfsAuth) httpActionValidator() lfshttp.ActionValidator {
	return lfshttp.ActionValidatorFunc(func(_ context.Context, req lfshttp.ActionValidateRequest) error {
		authHdr := strings.TrimSpace(req.Header("Authorization"))
		if !strings.HasPrefix(authHdr, "Bearer ") {
			return &transport.RequestDeniedError{Reason: "missing Bearer action token"}
		}
		tok := strings.TrimPrefix(authHdr, "Bearer ")
		tRepo, tPrin, tOp, tPair, err := a.parseAndVerifyActionToken(tok, req.Now)
		if err != nil {
			return &transport.RequestDeniedError{Reason: err.Error()}
		}
		if tRepo != req.Repo || tPrin != req.Principal || tOp != req.Operation || tPair != req.Pair {
			return &transport.RequestDeniedError{Reason: "presigned token scope mismatch"}
		}
		return nil
	})
}

func (a *lfsAuth) sshAuthenticateMinter() lfsssh.AuthenticateMinter {
	return lfsssh.AuthenticateMinterFunc(func(_ context.Context, req lfsssh.AuthenticateMintRequest) (lfsssh.AuthenticateReply, error) {
		return lfsssh.AuthenticateReply{
			Href:      fmt.Sprintf("%s/%s/info/lfs", a.publicBaseURL, req.Repo),
			Header:    map[string]string{"Authorization": "Bearer hybrid-" + string(req.Principal)},
			ExpiresIn: opt.Of(int64(600)),
		}, nil
	})
}

func (a *lfsAuth) sshTransferMinter() lfsssh.TransferActionMinter {
	return lfsssh.TransferActionMinterFunc(func(_ context.Context, req lfsssh.TransferMintRequest) (lfsssh.TransferMintResult, error) {
		expUnix := req.Now.Add(req.MaxTTL).Unix()
		ttl := opt.Of(int64(req.MaxTTL / time.Second))
		if req.Operation == lfs.TransferDownload {
			tok := a.signActionToken(req.Repo, req.Principal, lfs.TransferDownload, req.Pair, expUnix)
			return lfsssh.TransferMintResult{
				Download: lfsssh.NewAction(lfsssh.ActionSpec{ID: "dl", Token: tok, ExpiresIn: ttl}),
			}, nil
		}
		upTok := a.signActionToken(req.Repo, req.Principal, lfs.TransferUpload, req.Pair, expUnix)
		verTok := a.signActionToken(req.Repo, req.Principal, lfs.TransferVerify, req.Pair, expUnix)
		return lfsssh.TransferMintResult{
			Upload: lfsssh.NewAction(lfsssh.ActionSpec{ID: "up", Token: upTok, ExpiresIn: ttl}),
			Verify: lfsssh.NewAction(lfsssh.ActionSpec{ID: "ver", Token: verTok, ExpiresIn: ttl}),
		}, nil
	})
}

func (a *lfsAuth) sshTransferValidator() lfsssh.TransferActionValidator {
	return lfsssh.TransferActionValidatorFunc(func(_ context.Context, req lfsssh.TransferValidateRequest) error {
		tRepo, tPrin, tOp, tPair, err := a.parseAndVerifyActionToken(req.Token, req.Now)
		if err != nil || tRepo != req.Repo || tPrin != req.Principal || tOp != req.Operation || tPair != req.Pair {
			return &transport.RequestDeniedError{Reason: "invalid SSH v3 action token"}
		}
		return nil
	})
}
