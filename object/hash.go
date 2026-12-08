package object

import (
	"context"
	"crypto/fips140"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"hash"
	"io"
	"math"
	"strconv"
	"sync"

	"github.com/pjbgf/sha1cd"
)

const (
	maxHeaderBytes  = 32
	hashChunkBytes  = 32 * 1024
	maxMessageBytes = (uint64(1) << 61) - 1
)

type (
	objectDigest struct {
		primary  hash.Hash
		detector sha1cd.CollisionResistantHash
	}
	pooledHasher struct {
		digest objectDigest
		hdr    [maxHeaderBytes]byte
		sum    [SHA256RawSize]byte
		buf    [hashChunkBytes]byte
	}
	// RawHasher computes raw SHA-1DC or SHA-256 digests without adding a Git
	// object header, detecting shattered-prefix SHA-1 collisions via [RawHasher.SumID].
	RawHasher struct {
		format Format
		digest objectDigest
	}
)

var (
	sha1HasherPool   sync.Pool
	sha256HasherPool sync.Pool
)

func acquirePooledHasher(format Format) *pooledHasher {
	pool := &sha256HasherPool
	if format == SHA1 {
		pool = &sha1HasherPool
	}
	if v := pool.Get(); v != nil {
		ph := v.(*pooledHasher)
		ph.digest.reset()
		return ph
	}
	return &pooledHasher{digest: newObjectDigest(format)}
}

func releasePooledHasher(format Format, ph *pooledHasher) {
	if format == SHA1 {
		sha1HasherPool.Put(ph)
		return
	}
	sha256HasherPool.Put(ph)
}

func validateFormatKind(format Format, kind Kind) error {
	if !format.Valid() {
		return &InvalidIDError{Format: format}
	}
	return ValidateKind(kind)
}

func appendObjectHeader(dst []byte, kind Kind, size uint64) ([]byte, error) {
	if err := ValidateKind(kind); err != nil {
		return nil, err
	}
	header := append(strconv.AppendUint(append(append(dst, kind.String()...), ' '), size, 10), 0)
	if size > uint64(math.MaxInt64) || uint64(len(header))+size > maxMessageBytes {
		signedSize := int64(min(size, uint64(math.MaxInt64)))
		return nil, &LengthOutOfRangeError{Kind: kind, Length: signedSize}
	}
	return header, nil
}

// FormatObjectHeader formats the canonical "<kind> <size>\x00" object header and
// enforces the SHA-1 message-length ceiling ((1<<61)-1 total bytes).
func FormatObjectHeader(kind Kind, size uint64) ([]byte, error) {
	var framing [maxHeaderBytes]byte
	hdr, err := appendObjectHeader(framing[:0], kind, size)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(hdr))
	copy(out, hdr)
	return out, nil
}

// HashObject computes the Git object [ID] of length bytes from content framed
// with the canonical "<kind> <length>\x00" header under format.
func HashObject(ctx context.Context, format Format, kind Kind, length int64, content io.Reader) (ID, error) {
	if err := validateFormatKind(format, kind); err != nil {
		return ID{}, err
	}
	if length < 0 {
		return ID{}, &LengthOutOfRangeError{Kind: kind, Length: length}
	}
	var hdrStack [maxHeaderBytes]byte
	if _, err := appendObjectHeader(hdrStack[:0], kind, uint64(length)); err != nil {
		return ID{}, err
	}
	if length > 0 && content == nil {
		panic("object: nil io.Reader with positive length is misuse")
	}
	if err := checkContext(ctx); err != nil {
		return ID{}, err
	}
	ph := acquirePooledHasher(format)
	defer releasePooledHasher(format, ph)

	header, _ := appendObjectHeader(ph.hdr[:0], kind, uint64(length))
	ph.digest.write(header)
	for remaining := length; remaining > 0; {
		request := int(min(remaining, int64(len(ph.buf))))
		n, readErr := content.Read(ph.buf[:request])
		if readErr != nil && readErr != io.EOF {
			return ID{}, readErr
		}
		if n < 0 || n > request {
			return ID{}, &InvalidContentReadError{Count: n, BufferSize: request}
		}
		ph.digest.write(ph.buf[:n])
		remaining -= int64(n)
		if readErr == io.EOF && remaining > 0 {
			return ID{}, &LengthMismatchError{Declared: uint64(length), Actual: uint64(length - remaining)}
		}
		if err := checkContext(ctx); err != nil {
			return ID{}, err
		}
	}
	return ph.digest.resultInto(format, &ph.sum)
}

func hashStrings(ctx context.Context, format Format, kind Kind, total uint64, s1, s2 string) (ID, error) {
	ph := acquirePooledHasher(format)
	defer releasePooledHasher(format, ph)

	header, err := appendObjectHeader(ph.hdr[:0], kind, total)
	if err != nil {
		return ID{}, err
	}
	ph.digest.write(header)
	for _, s := range [2]string{s1, s2} {
		for len(s) > 0 {
			n := copy(ph.buf[:], s)
			ph.digest.write(ph.buf[:n])
			s = s[n:]
			if err := checkContext(ctx); err != nil {
				return ID{}, err
			}
		}
	}
	return ph.digest.resultInto(format, &ph.sum)
}

// ComputeID opens content and computes its Git object [ID] under format and kind.
func ComputeID(ctx context.Context, format Format, kind Kind, content Content) (ID, error) {
	if err := validateFormatKind(format, kind); err != nil {
		return ID{}, err
	}
	if content == nil {
		panic("object: nil Content is misuse")
	}
	switch c := content.(type) {
	case stringContent:
		if err := checkContext(ctx); err != nil {
			return ID{}, err
		}
		return hashStrings(ctx, format, kind, uint64(len(c)), string(c), "")
	case *framedContent:
		if sc, ok := c.body.(stringContent); ok {
			if err := checkContext(ctx); err != nil {
				return ID{}, err
			}
			total := uint64(len(c.headerPrefix)) + uint64(len(sc))
			return hashStrings(ctx, format, kind, total, c.headerPrefix, string(sc))
		}
	}
	uSize, err := content.Size(ctx)
	if err != nil {
		return ID{}, err
	}
	var hdrStack [maxHeaderBytes]byte
	if _, err := appendObjectHeader(hdrStack[:0], kind, uSize); err != nil {
		return ID{}, err
	}
	rc, err := content.Open(ctx)
	if err != nil {
		return ID{}, err
	}
	id, hashErr := HashObject(ctx, format, kind, int64(uSize), rc)
	return id, errors.Join(hashErr, rc.Close())
}
func newObjectDigest(format Format) objectDigest {
	if format == SHA1 {
		var primary hash.Hash
		fips140.WithoutEnforcement(func() { primary = sha1.New() })
		return objectDigest{primary: primary, detector: sha1cd.New().(sha1cd.CollisionResistantHash)}
	}
	return objectDigest{primary: sha256.New()}
}
func (d objectDigest) reset() {
	fips140.WithoutEnforcement(func() { d.primary.Reset() })
	if d.detector != nil {
		d.detector.Reset()
	}
}
func (d objectDigest) write(p []byte) {
	fips140.WithoutEnforcement(func() { _, _ = d.primary.Write(p) })
	if d.detector != nil {
		_, _ = d.detector.Write(p)
	}
}
func (d objectDigest) resultInto(format Format, sum *[SHA256RawSize]byte) (ID, error) {
	var collision bool
	if d.detector != nil {
		_, collision = d.detector.CollisionResistantSum(sum[:0])
	}
	fips140.WithoutEnforcement(func() { copy(sum[:], d.primary.Sum(sum[:0])) })
	if collision {
		id := ID{format: SHA1}
		copy(id.digest[:SHA1RawSize], sum[:SHA1RawSize])
		return ID{}, &CollisionDetectedError{SHA1: id}
	}
	var out [SHA256RawSize]byte
	switch format {
	case SHA1:
		copy(out[:SHA1RawSize], sum[:SHA1RawSize])
	case SHA256:
		out = *sum
	}
	return ID{format: format, digest: out}, nil
}
func (d objectDigest) result(format Format) (ID, error) {
	var sum [SHA256RawSize]byte
	return d.resultInto(format, &sum)
}

// NewRawHasher returns a new streaming [RawHasher] for format.
func NewRawHasher(format Format) (*RawHasher, error) {
	if !format.Valid() {
		return nil, &InvalidIDError{Format: format}
	}
	return &RawHasher{format: format, digest: newObjectDigest(format)}, nil
}

// Write appends p to the running digest.
func (h *RawHasher) Write(p []byte) (int, error) { h.digest.write(p); return len(p), nil }

// SumID returns the finalized digest as an [ID], or [*CollisionDetectedError]
// if a SHA-1 collision attack was detected.
func (h *RawHasher) SumID() (ID, error) { return h.digest.result(h.format) }

type fipsExemptHash struct {
	inner hash.Hash
}

func (h fipsExemptHash) Write(p []byte) (int, error) {
	var (
		n   int
		err error
	)
	fips140.WithoutEnforcement(func() { n, err = h.inner.Write(p) })
	return n, err
}

func (h fipsExemptHash) Sum(b []byte) []byte {
	var out []byte
	fips140.WithoutEnforcement(func() { out = h.inner.Sum(b) })
	return out
}

func (h fipsExemptHash) Reset() {
	fips140.WithoutEnforcement(func() { h.inner.Reset() })
}

func (h fipsExemptHash) Size() int      { return h.inner.Size() }
func (h fipsExemptHash) BlockSize() int { return h.inner.BlockSize() }

// NewHMAC returns an RFC 2104 HMAC [hash.Hash] keyed by key using the standard
// hash algorithm corresponding to format ([SHA1] or [SHA256]).
func NewHMAC(format Format, key []byte) (hash.Hash, error) {
	var newHash func() hash.Hash
	switch format {
	case SHA1:
		newHash = sha1.New
	case SHA256:
		newHash = sha256.New
	default:
		return nil, &InvalidIDError{Format: format}
	}
	var inner hash.Hash
	fips140.WithoutEnforcement(func() { inner = hmac.New(newHash, key) })
	return fipsExemptHash{inner: inner}, nil
}
