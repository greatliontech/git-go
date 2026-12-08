package transport_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/greatliontech/git-go/lib/opt"
	"github.com/greatliontech/git-go/object"
	"github.com/greatliontech/git-go/object/signature"
	"github.com/greatliontech/git-go/pktline"
	"github.com/greatliontech/git-go/reference"
	"github.com/greatliontech/git-go/transport"
	"github.com/greatliontech/stipulator/stipulate"
	"pgregory.net/rapid"
)

func TestPushCommandsCertificatesExclusivityAndReports(t *testing.T) {
	t.Parallel()
	stipulate.Covers(t,
		"REQ-protocol-push-commands",
		"REQ-protocol-push-capability-space",
		"REQ-protocol-push-null",
		"REQ-protocol-push-options",
		"REQ-protocol-push-pack",
		"REQ-protocol-push-features",
		"REQ-protocol-certificate-nonce-wire",
		"REQ-protocol-certificate-envelope",
		"REQ-protocol-certificate-content",
		"REQ-protocol-certificate-exclusivity",
		"REQ-protocol-report",
		"REQ-protocol-report-v2",
		"REQ-protocol-report-sideband",
		"REQ-protocol-text-lf",
		"REQ-protocol-text-write",
		"REQ-protocol-binary",
	)

	ctx := context.Background()
	lim := transport.DefaultWireLimits()

	advCaps := transport.NewCapabilityList(
		transport.Capability{Name: "report-status"},
		transport.Capability{Name: "report-status-v2"},
		transport.Capability{Name: "delete-refs"},
		transport.Capability{Name: "quiet"},
		transport.Capability{Name: "atomic"},
		transport.Capability{Name: "ofs-delta"},
		transport.Capability{Name: "push-options"},
		transport.Capability{Name: "side-band-64k"},
		transport.Capability{Name: "push-cert", Value: "1700000000-nonce_ok.1/2+3=", HasValue: true},
	)

	nullID, _ := object.SHA1.NullID()
	oldID := testSHA1ID(1)
	newID := testSHA1ID(2)

	// 1. Nonce grammar validation (`REQ-protocol-certificate-nonce-wire`).
	if err := transport.ValidatePushCertNonce("1700000000-nonce_ok.1/2+3=", pktline.DirectionRead, transport.ServiceReceivePack, transport.ProtocolV0, "adv"); err != nil {
		t.Fatalf("valid nonce rejected: %v", err)
	}
	for _, badNonce := range []string{"", "bad space", "bad:colon", string(bytes.Repeat([]byte{'a'}, 256))} {
		if err := transport.ValidatePushCertNonce(badNonce, pktline.DirectionRead, transport.ServiceReceivePack, transport.ProtocolV0, "adv"); !errors.Is(err, transport.ErrProtocol) {
			t.Fatalf("expected ErrProtocol for invalid nonce %q, got %v", badNonce, err)
		}
	}

	// 2. Unsigned push request with empty push-option (`0004`) + leading space after NUL on read.
	unsignedReq := transport.PushRequest{
		Format: object.SHA1,
		Commands: []transport.PushCommand{
			{Old: nullID, New: newID, Ref: reference.MustNewName("refs/heads/main")},
			{Old: oldID, New: nullID, Ref: reference.MustNewName("refs/heads/stale")},
		},
		Features: transport.PushFeatures{
			ReportStatus:   true,
			ReportStatusV2: true,
			Atomic:         true,
			PushOptions:    true,
			SideBand64k:    true,
		},
		PushOptions: []string{"ci.skip", ""},
	}
	if !unsignedReq.NeedsPack() || !unsignedReq.Commands[0].IsCreation() || !unsignedReq.Commands[1].IsDeletion() {
		t.Fatalf("PushRequest/PushCommand helper predicates wrong")
	}

	var pushBuf bytes.Buffer
	pWr, _ := transport.NewProtocolWriter(&pushBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "push", lim)
	if err := transport.WritePushRequest(ctx, pWr, unsignedReq, advCaps, nil, transport.ProtocolV0, lim); err != nil {
		t.Fatalf("WritePushRequest(unsigned): %v", err)
	}
	pRd, _ := transport.NewProtocolReader(&pushBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "push", lim)
	parsedUnsigned, err := transport.ReadPushRequest(ctx, pRd, advCaps, object.SHA1, nil, transport.ProtocolV0, lim)
	if err != nil {
		t.Fatalf("ReadPushRequest(unsigned): %v", err)
	}
	if len(parsedUnsigned.PushOptions) != 2 || parsedUnsigned.PushOptions[0] != "ci.skip" || parsedUnsigned.PushOptions[1] != "" {
		t.Fatalf("expected empty push option preserved without added LF, got %#v", parsedUnsigned.PushOptions)
	}

	// Deletion-only push NeedsPack() == false; both old & new null -> ErrProtocol.
	delOnly := transport.PushRequest{
		Format:   object.SHA1,
		Commands: []transport.PushCommand{{Old: oldID, New: nullID, Ref: reference.MustNewName("refs/heads/gone")}},
	}
	if delOnly.NeedsPack() {
		t.Fatalf("deletion-only push must not require a pack")
	}
	var badNullBuf bytes.Buffer
	bnWr, _ := transport.NewProtocolWriter(&badNullBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "push", lim)
	if err := transport.WritePushRequest(ctx, bnWr, transport.PushRequest{
		Format:   object.SHA1,
		Commands: []transport.PushCommand{{Old: nullID, New: nullID, Ref: reference.MustNewName("refs/heads/main")}},
	}, advCaps, nil, transport.ProtocolV0, lim); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("expected ErrProtocol when both old and new are null, got %v", err)
	}

	// 3. Certified push over open signature format (SSHSIG + custom format) & exclusivity checks.
	customSigFmt := signature.MustNewArmorFormat("custom-sig", signature.ArmorBlock{
		OpenMarker:  "-----BEGIN CUSTOM SIGNATURE-----",
		CloseMarker: "-----END CUSTOM SIGNATURE-----",
	})
	certCmds := []transport.PushCommand{
		{Old: oldID, New: newID, Ref: reference.MustNewName("refs/heads/main")},
	}
	certOpts := []string{"deploy=prod", ""}
	signedPayload, err := transport.FormatPushCertificatePayload(
		object.SHA1,
		"Alice <alice@example.com> 1700000000 +0000",
		"https://example.com/repo.git",
		true,
		"1700000000-nonce_ok.1/2+3=",
		certOpts,
		certCmds,
		transport.ProtocolV0,
	)
	if err != nil {
		t.Fatalf("FormatPushCertificatePayload: %v", err)
	}
	detachedArmor := []byte("-----BEGIN CUSTOM SIGNATURE-----\nYWJjZGVm\n-----END CUSTOM SIGNATURE-----\n")
	fullCertRaw := append(append([]byte(nil), signedPayload...), detachedArmor...)
	parsedCert, err := transport.ParsePushCertificate(fullCertRaw, object.SHA1, []signature.Format{signature.OpenPGP, signature.SSH, customSigFmt}, pktline.DirectionRead, transport.ProtocolV0)
	if err != nil {
		t.Fatalf("ParsePushCertificate(custom): %v", err)
	}
	if !bytes.Equal(parsedCert.SignedPayload(), signedPayload) || !bytes.Equal(parsedCert.Signature(), detachedArmor) {
		t.Fatalf("ParsePushCertificate altered signed payload or detached signature bytes")
	}
	builtCert, err := transport.NewPushCertificate(
		object.SHA1,
		"Alice <alice@example.com> 1700000000 +0000",
		"https://example.com/repo.git",
		true,
		"1700000000-nonce_ok.1/2+3=",
		certOpts,
		certCmds,
		detachedArmor,
		[]signature.Format{customSigFmt},
		transport.ProtocolV0,
	)
	if err != nil || !bytes.Equal(builtCert.SignedPayload(), signedPayload) || len(builtCert.Commands()) != 1 {
		t.Fatalf("NewPushCertificate mismatch: (%+v, %v)", builtCert, err)
	}

	// Nested opening armor marker inside detached signature MUST be rejected (`REQ-protocol-certificate-fields`).
	nestedSig := []byte("-----BEGIN CUSTOM SIGNATURE-----\n-----BEGIN PGP SIGNATURE-----\nYWJj\n-----END CUSTOM SIGNATURE-----\n")
	nestedRaw := append(append([]byte(nil), signedPayload...), nestedSig...)
	if _, err := transport.ParsePushCertificate(nestedRaw, object.SHA1, []signature.Format{signature.OpenPGP, customSigFmt}, pktline.DirectionRead, transport.ProtocolV0); !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("expected ErrProtocol on nested opening signature armor marker, got %v", err)
	}

	// Exclusivity violation 1: unsigned Commands alongside Certificate -> ErrCertificateMismatch & ErrProtocol.
	var exclBuf bytes.Buffer
	exWr, _ := transport.NewProtocolWriter(&exclBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "push", lim)
	err = transport.WritePushRequest(ctx, exWr, transport.PushRequest{
		Format:      object.SHA1,
		Commands:    certCmds,
		Certificate: &parsedCert,
		Features:    transport.PushFeatures{ReportStatus: true, PushOptions: true},
		PushOptions: certOpts,
	}, advCaps, []signature.Format{customSigFmt}, transport.ProtocolV0, lim)
	if !errors.Is(err, transport.ErrCertificateMismatch) || !errors.Is(err, transport.ErrProtocol) {
		t.Fatalf("expected ErrCertificateMismatch + ErrProtocol when unsigned commands accompany push-cert, got %v", err)
	}

	// Exclusivity violation 2: outer PushOptions mismatch certified push-option headers -> ErrCertificateMismatch.
	err = transport.WritePushRequest(ctx, exWr, transport.PushRequest{
		Format:      object.SHA1,
		Certificate: &parsedCert,
		Features:    transport.PushFeatures{ReportStatus: true, PushOptions: true},
		PushOptions: []string{"deploy=staging", ""},
	}, advCaps, []signature.Format{customSigFmt}, transport.ProtocolV0, lim)
	if !errors.Is(err, transport.ErrCertificateMismatch) {
		t.Fatalf("expected ErrCertificateMismatch on mismatched outer push-options, got %v", err)
	}

	// Valid certified push round-trip (also testing leading space after NUL on push-cert header!).
	var certWire bytes.Buffer
	cWr, _ := transport.NewProtocolWriter(&certWire, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "push", lim)
	if err := transport.WritePushRequest(ctx, cWr, transport.PushRequest{
		Format:      object.SHA1,
		Certificate: &parsedCert,
		Features:    transport.PushFeatures{ReportStatus: true, PushOptions: true, SideBand64k: true},
		PushOptions: certOpts,
	}, advCaps, []signature.Format{customSigFmt}, transport.ProtocolV0, lim); err != nil {
		t.Fatalf("WritePushRequest(certified): %v", err)
	}
	cRd, _ := transport.NewProtocolReader(&certWire, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "push", lim)
	gotCertReq, err := transport.ReadPushRequest(ctx, cRd, advCaps, object.SHA1, []signature.Format{customSigFmt}, transport.ProtocolV0, lim)
	if err != nil {
		t.Fatalf("ReadPushRequest(certified): %v", err)
	}
	if gotCertReq.Certificate == nil || !bytes.Equal(gotCertReq.Certificate.SignedPayload(), signedPayload) || !gotCertReq.NeedsPack() {
		t.Fatalf("ReadPushRequest(certified) mismatch: %+v", gotCertReq)
	}

	// REQ-protocol-input-first: FormatMismatchError precedes unadvertised shallow ProtocolError, and dual-format SHA256 push works!
	var fme *object.FormatMismatchError
	sha256ID := testSHA256ID(33)
	var prePushBuf bytes.Buffer
	prePushWr, _ := transport.NewProtocolWriter(&prePushBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "push", lim)
	err = transport.WritePushRequest(ctx, prePushWr, transport.PushRequest{
		Format:   object.SHA1,
		Commands: []transport.PushCommand{{Old: nullID, New: newID, Ref: reference.MustNewName("refs/heads/main")}},
		Shallow:  []object.ID{sha256ID},
	}, advCaps, nil, transport.ProtocolV0, lim)
	if !errors.As(err, &fme) || prePushBuf.Len() != 0 {
		t.Fatalf("expected FormatMismatchError ahead of unadvertised shallow ProtocolError with 0 bytes written, got err=%v len=%d", err, prePushBuf.Len())
	}

	dualPushAdv := transport.NewCapabilityList(
		transport.Capability{Name: "report-status"},
		transport.Capability{Name: "object-format", Value: "sha1", HasValue: true},
		transport.Capability{Name: "object-format", Value: "sha256", HasValue: true},
	)
	null256, _ := object.SHA256.NullID()
	var dualPushBuf bytes.Buffer
	dpWr, _ := transport.NewProtocolWriter(&dualPushBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "push", lim)
	if err := transport.WritePushRequest(ctx, dpWr, transport.PushRequest{
		Format:   object.SHA256,
		Commands: []transport.PushCommand{{Old: null256, New: sha256ID, Ref: reference.MustNewName("refs/heads/main")}},
		Features: transport.PushFeatures{ReportStatus: true},
	}, dualPushAdv, nil, transport.ProtocolV0, lim); err != nil {
		t.Fatalf("WritePushRequest(dual SHA256): %v", err)
	}
	dpRd, _ := transport.NewProtocolReader(&dualPushBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "push", lim)
	dpGot, err := transport.ReadPushRequest(ctx, dpRd, dualPushAdv, object.FormatUnset, nil, transport.ProtocolV0, lim)
	if err != nil || dpGot.Format != object.SHA256 || len(dpGot.Commands) != 1 || dpGot.Commands[0].New != sha256ID {
		t.Fatalf("ReadPushRequest(dual SHA256) = (%+v, %v)", dpGot, err)
	}

	// 4. Push status report v1 and v2 inside side-band-64k (`REQ-protocol-report`, `REQ-protocol-report-v2`, `REQ-protocol-report-sideband`).
	rep := transport.PushReport{
		UnpackStatus: "ok",
		Commands: []transport.CommandStatusReport{
			{
				Ref:          reference.MustNewName("refs/for/main"),
				OK:           true,
				OptionRef:    reference.MustNewName("refs/changes/42/1042/1"),
				HasOptionRef: true,
				OldOID:       oldID,
				HasOldOID:    true,
				NewOID:       newID,
				HasNewOID:    true,
				ForcedUpdate: true,
			},
			{
				Ref:    reference.MustNewName("refs/heads/locked"),
				OK:     false,
				Reason: "branch protected",
			},
		},
	}
	var repBuf bytes.Buffer
	rWr, _ := transport.NewProtocolWriter(&repBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "report", lim)
	if err := transport.WritePushReport(ctx, rWr, object.SHA1, rep, true, true, transport.ProtocolV0, lim); err != nil {
		t.Fatalf("WritePushReport(v2, sideband64k): %v", err)
	}
	rRd, _ := transport.NewProtocolReader(&repBuf, transport.ServiceReceivePack, opt.Of(transport.ProtocolV0), "report", lim)
	gotRep, err := transport.ReadPushReport(ctx, rRd, object.SHA1, true, true, nil, transport.ProtocolV0, lim)
	if err != nil {
		t.Fatalf("ReadPushReport(v2, sideband64k): %v", err)
	}
	if gotRep.UnpackStatus != "ok" || len(gotRep.Commands) != 2 {
		t.Fatalf("PushReport mismatch: %+v", gotRep)
	}
	c0 := gotRep.Commands[0]
	if !c0.OK || !c0.HasOptionRef || c0.OptionRef.String() != "refs/changes/42/1042/1" || c0.OldOID != oldID || c0.NewOID != newID || !c0.ForcedUpdate {
		t.Fatalf("report-status-v2 options mismatch: %+v", c0)
	}
	if gotRep.Commands[1].OK || gotRep.Commands[1].Reason != "branch protected" {
		t.Fatalf("ng reason mismatch: %+v", gotRep.Commands[1])
	}

	rapid.Check(t, func(rt *rapid.T) {
		nonce := rapid.StringMatching(`[0-9A-Za-z_./+=-]{1,64}`).Draw(rt, "nonce")
		if err := transport.ValidatePushCertNonce(nonce, pktline.DirectionWrite, transport.ServiceReceivePack, transport.ProtocolV0, "adv"); err != nil {
			rt.Fatalf("valid nonce %q rejected: %v", nonce, err)
		}
	})
}
