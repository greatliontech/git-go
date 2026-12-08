package loose

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"slices"
	"strconv"

	"github.com/greatliontech/git-go/lib/zlibstream"
	"github.com/greatliontech/git-go/object"
)

func validateVerifyArgs(ctx context.Context, op string, format object.Format, expectedID object.ID, report *object.VerifyReport) error {
	if report == nil {
		panic("loose: nil *VerifyReport in " + op + " is misuse")
	}
	if !format.Valid() {
		return &object.InvalidIDError{Format: format}
	}
	if !expectedID.IsSet() || expectedID.IsNull() {
		return &object.InvalidLookupArgumentError{ID: expectedID}
	}
	if expectedID.Format() != format {
		return &object.FormatMismatchError{Expected: format, Actual: expectedID.Format(), ID: expectedID}
	}
	return checkContext(ctx)
}

func addLooseFinding(report *object.VerifyReport, path string, id object.ID, check string, status object.VerificationStatus, expected, observed string, declType []byte) {
	report.Findings = append(report.Findings, object.VerificationFinding{
		Subject: object.PhysicalSubjectLooseObject, Path: path, IndexRow: -1, ClaimedID: id, Check: check, Status: status,
		Expected: expected, Observed: observed, DeclaredType: declType,
	})
}

// VerifyLooseStream verifies a loose object stream r at location against
// expectedID and format in constant memory, appending any findings to report.
func VerifyLooseStream(ctx context.Context, format object.Format, r io.Reader, location string, expectedID object.ID, report *object.VerifyReport) error {
	return VerifyLooseStreamWithOptions(ctx, format, r, location, expectedID, report, object.VerifyOptions{})
}

// VerifyLooseStreamWithOptions verifies a loose object stream r at location
// against expectedID and format, invoking opts.OnRawCopy on intact decoded
// payloads when non-nil.
func VerifyLooseStreamWithOptions(ctx context.Context, format object.Format, r io.Reader, location string, expectedID object.ID, report *object.VerifyReport, opts object.VerifyOptions) error {
	if r == nil {
		panic("loose: nil io.Reader in VerifyLooseStream is misuse")
	}
	if err := validateVerifyArgs(ctx, "VerifyLooseStream", format, expectedID, report); err != nil {
		return err
	}

	br, pooled := acquireBufferedByteReader(r, &looseStreamBufPool, streamChunkBytes)
	defer releaseBufferedByteReader(&looseStreamBufPool, pooled)

	zs, err := zlibstream.OpenByteReader(br, false)
	if err != nil {
		if zs.SourceErr() != nil {
			return &object.StorageFailureError{ID: expectedID, Location: location, Cause: zs.SourceErr()}
		}
		if errors.Is(err, zlibstream.ErrInvalidHeader) || errors.Is(err, zlibstream.ErrPresetDictionary) {
			addLooseFinding(report, location, expectedID, "loose-zlib-header", object.StatusDamaged, "RFC 1950 header without preset dictionary", err.Error(), nil)
		} else {
			addLooseFinding(report, location, expectedID, "loose-zlib-stream", object.StatusDamaged, "valid zlib stream", err.Error(), nil)
		}
		return nil
	}

	kind, declaredSize, hdrErr := readAndParseLooseHeaderPrefix(zs, expectedID, location)
	if hdrErr != nil {
		_ = zs.Close()
		if zs.SourceErr() != nil {
			return &object.StorageFailureError{ID: expectedID, Location: location, Cause: zs.SourceErr()}
		}
		var ce *object.CorruptError
		var declType []byte
		if errors.As(hdrErr, &ce) && len(ce.DeclaredType) > 0 {
			declType = slices.Clone(ce.DeclaredType)
		}
		addLooseFinding(report, location, expectedID, "loose-header", object.StatusDamaged, "valid <type> <canonical-size>\\x00 header", hdrErr.Error(), declType)
		return nil
	}

	hasher, _ := object.NewRawHasher(format)
	var hdr [maxLooseHeaderBytes]byte
	hdrSlice := appendLooseHeader(hdr[:0], kind, declaredSize)
	_, _ = hasher.Write(hdrSlice)

	var payloadBuf bytes.Buffer
	collectRaw := opts.OnRawCopy != nil

	var actualSize uint64
	var readErr error
	var buf [streamChunkBytes]byte
	for {
		if err := checkContext(ctx); err != nil {
			_ = zs.Close()
			return err
		}
		n, rErr := zs.Read(buf[:])
		if n > 0 {
			actualSize += uint64(n)
			_, _ = hasher.Write(buf[:n])
			if collectRaw {
				_, _ = payloadBuf.Write(buf[:n])
			}
		}
		if rErr != nil {
			if rErr != io.EOF {
				readErr = rErr
			}
			break
		}
	}
	zCloseErr := zs.Close()
	if zs.SourceErr() != nil {
		return &object.StorageFailureError{ID: expectedID, Location: location, Cause: zs.SourceErr()}
	}
	if zErr := cmp.Or(readErr, zCloseErr); zErr != nil {
		addLooseFinding(report, location, expectedID, "loose-zlib-payload", object.StatusDamaged, "complete zlib stream with valid Adler-32", zErr.Error(), nil)
		return nil
	}

	if tErr := zs.VerifyNoTrailingBytes(); tErr != nil {
		if zs.SourceErr() != nil {
			return &object.StorageFailureError{ID: expectedID, Location: location, Cause: zs.SourceErr()}
		}
		addLooseFinding(report, location, expectedID, "loose-trailing-bytes", object.StatusDamaged, "no bytes following zlib stream", "trailing bytes present", nil)
		return nil
	}
	if actualSize != declaredSize {
		addLooseFinding(report, location, expectedID, "loose-size", object.StatusDamaged, strconv.FormatUint(declaredSize, 10), strconv.FormatUint(actualSize, 10), nil)
		return nil
	}
	if declaredSize >= (1<<61)-uint64(len(hdrSlice)) {
		addLooseFinding(report, location, expectedID, "loose-hash", object.StatusDamaged, expectedID.String(), "framed object length exceeds hash message limit", nil)
		return nil
	}
	actualID, hErr := hasher.SumID()
	if hErr != nil {
		addLooseFinding(report, location, expectedID, "loose-hash", object.StatusDamaged, expectedID.String(), hErr.Error(), nil)
		return nil
	}
	if actualID != expectedID {
		addLooseFinding(report, location, expectedID, "loose-identity", object.StatusDamaged, expectedID.String(), actualID.String(), nil)
		return nil
	}
	if collectRaw {
		return opts.OnRawCopy(ctx, location, 0, expectedID, []byte(kind.String()), payloadBuf.Bytes())
	}
	return nil
}
