// Package http implements symmetric Git LFS HTTP Batch, Basic payload
// transfer (including resumable HTTP Range downloads), tus 1.0.0
// offset-continuation uploads, the HTTP File Locking API ([LockClient],
// [LockServer]), destination-bound Basic and SPNEGO Negotiate authentication,
// and HTTP server handlers ([Server], [NewServer], [RequestAuthenticator]) over
// narrow lfs payload/lock store, authorization, and action-minting interfaces
// without requiring an assembled repository.
//
// Single-pass verified GET downloads served by [Server] abort mid-stream
// payload corruption detected after response headers are committed by panicking
// with [net/http.ErrAbortHandler]. Any custom HTTP recovery middleware wrapping
// [Server] must re-panic [net/http.ErrAbortHandler] so net/http terminates the
// incomplete response stream rather than treating it as complete.
package http

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/lfs"
	"github.com/greatliontech/git-go/lib/opt"
)

const (
	// MediaTypeLFSJSON is the Accept and response media type for the Git LFS HTTP
	// API.
	MediaTypeLFSJSON = "application/vnd.git-lfs+json"
	// MediaTypeLFSJSONUTF8 is the Content-Type sent on Git LFS batch requests.
	MediaTypeLFSJSONUTF8 = "application/vnd.git-lfs+json; charset=utf-8"
	// MediaTypeOctetStream is the default upload Content-Type when an action
	// supplies no explicit Content-Type header.
	MediaTypeOctetStream = "application/octet-stream"
	// MediaTypeTusOffsetStream is the Content-Type required on tus 1.0.0 PATCH
	// requests.
	MediaTypeTusOffsetStream = "application/offset+octet-stream"
	// TusProtocolVersion is the tus protocol version (`1.0.0`).
	TusProtocolVersion = "1.0.0"
)

// DeriveDefaultLFSEndpoint derives the default HTTP(S) LFS endpoint from a
// repository URL by removing at most one trailing `/` from the path, appending
// `.git` unless the remaining path already ends in `.git`, and appending
// `/info/lfs` while preserving authority, query, and fragment without treating
// percent-encoded characters as path delimiters.
func DeriveDefaultLFSEndpoint(rawURL string) (string, error) {
	if strings.ContainsAny(rawURL, "\x00\r\n") {
		return "", &lfs.EndpointUnavailableError{
			Op:       "derive-endpoint",
			Endpoint: lfs.RedactEndpoint(rawURL),
			Reason:   "URL contains control bytes",
		}
	}
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme == "" || u.Host == "" || u.Opaque != "" {
		return "", &lfs.EndpointUnavailableError{
			Op:       "derive-endpoint",
			Endpoint: lfs.RedactEndpoint(rawURL),
			Reason:   "invalid hierarchical URL for LFS endpoint derivation",
			Cause:    credential.RedactError(err),
		}
	}

	// Preserve raw percent-encoding in RawPath when present without treating
	// percent-encoded bytes as path delimiters.
	escPath := u.EscapedPath()
	escPath = strings.TrimSuffix(escPath, "/")
	if !strings.HasSuffix(escPath, ".git") {
		escPath += ".git"
	}
	escPath += "/info/lfs"
	if !strings.HasPrefix(escPath, "/") {
		escPath = "/" + escPath
	}

	decodedPath, uErr := url.PathUnescape(escPath)
	if uErr != nil {
		return "", &lfs.EndpointUnavailableError{
			Op:       "derive-endpoint",
			Endpoint: lfs.RedactEndpoint(rawURL),
			Reason:   "malformed percent-encoding in URL path",
			Cause:    credential.RedactError(uErr),
		}
	}
	out := *u
	out.Path = decodedPath
	out.RawPath = escPath
	return out.String(), nil
}

// BatchEndpointURL appends `/objects/batch` (or another relative API suffix) to
// `endpoint` after removing trailing slashes from its path while preserving
// query and fragment components.
func BatchEndpointURL(endpoint string) (string, error) {
	return AppendEndpointPath(endpoint, "/objects/batch")
}

// AppendEndpointPath appends `relSuffix` (starting with `/`) to `endpoint`
// after removing trailing slashes from `endpoint`'s path, preserving authority,
// query, and fragment.
func AppendEndpointPath(endpoint, relSuffix string) (string, error) {
	if strings.ContainsAny(endpoint, "\x00\r\n") {
		return "", &lfs.InvalidOptionsError{
			Op:     "endpoint-url",
			Option: "Endpoint",
			Reason: "endpoint contains control bytes",
		}
	}
	u, err := url.Parse(endpoint)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Opaque != "" {
		return "", &lfs.InvalidOptionsError{
			Op:     "endpoint-url",
			Option: "Endpoint",
			Value:  lfs.RedactEndpoint(endpoint),
			Reason: "endpoint must be an http:// or https:// URL",
			Cause:  credential.RedactError(err),
		}
	}
	escBase := strings.TrimRight(u.EscapedPath(), "/")
	if !strings.HasPrefix(relSuffix, "/") {
		relSuffix = "/" + relSuffix
	}
	escFull := escBase + relSuffix
	decFull, uErr := url.PathUnescape(escFull)
	if uErr != nil {
		return "", &lfs.InvalidOptionsError{
			Op:     "endpoint-url",
			Option: "Endpoint",
			Reason: "malformed percent-encoding in endpoint path",
		}
	}
	out := *u
	out.Path = decFull
	out.RawPath = escFull
	return out.String(), nil
}

// BatchRequest represents an LFS HTTP batch request.
type BatchRequest struct {
	Operation lfs.TransferOperation
	Objects   []lfs.PayloadPair
	Transfers []string
	RefName   string
	HashAlgo  string
}

// EncodeBatchRequest encodes req as compact UTF-8 JSON in exact field order
// `operation`, `objects` (`[{oid,size}]`), `transfers`, optional `ref`
// (`{name}`), and `hash_algo` (`sha256`), without a terminal LF and using exact
// decimal integers.
func EncodeBatchRequest(req BatchRequest) ([]byte, error) {
	if !req.Operation.ValidDirection() {
		return nil, &lfs.InvalidOptionsError{
			Op:     "encode-batch",
			Option: "Operation",
			Value:  string(req.Operation),
			Reason: "BatchRequest.Operation must be download or upload",
		}
	}
	dedup, err := lfs.ValidateBatchPairs("encode-batch", req.Objects)
	if err != nil {
		return nil, err
	}
	hashAlgo := req.HashAlgo
	if hashAlgo == "" {
		hashAlgo = "sha256"
	}
	if hashAlgo != "sha256" {
		return nil, &lfs.InvalidOptionsError{
			Op:     "encode-batch",
			Option: "HashAlgo",
			Value:  hashAlgo,
			Reason: "client BatchRequest.HashAlgo must be sha256",
		}
	}
	transfers := req.Transfers
	if len(transfers) == 0 {
		transfers = []string{"basic"}
	}
	for _, tr := range transfers {
		if tr == "" {
			return nil, &lfs.InvalidOptionsError{
				Op:     "encode-batch",
				Option: "Transfers",
				Reason: "transfer adapter name must be non-empty",
			}
		}
	}

	var buf bytes.Buffer
	buf.WriteString(`{"operation":`)
	opBytes, _ := json.Marshal(string(req.Operation))
	buf.Write(opBytes)

	buf.WriteString(`,"objects":[`)
	for i, p := range dedup {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.WriteString(`{"oid":"`)
		buf.WriteString(p.OID.Hex())
		buf.WriteString(`","size":`)
		buf.WriteString(strconv.FormatInt(p.Size, 10))
		buf.WriteByte('}')
	}
	buf.WriteByte(']')

	buf.WriteString(`,"transfers":[`)
	for i, tr := range transfers {
		if i > 0 {
			buf.WriteByte(',')
		}
		tb, _ := json.Marshal(tr)
		buf.Write(tb)
	}
	buf.WriteByte(']')

	if req.RefName != "" {
		buf.WriteString(`,"ref":{"name":`)
		rb, _ := json.Marshal(req.RefName)
		buf.Write(rb)
		buf.WriteByte('}')
	}

	buf.WriteString(`,"hash_algo":"sha256"}`)
	return buf.Bytes(), nil
}

// RawBatchObject holds the raw `(OID, Size)` pair from an inbound batch request
// before SHA-256 validation so hash-algorithm mismatches can answer HTTP 200
// with per-object 409 errors ahead of SHA-256 digest checks.
type RawBatchObject struct {
	OID  string
	Size int64
}

// ParsedBatchRequest holds a strictly decoded inbound HTTP batch request.
type ParsedBatchRequest struct {
	Operation  lfs.TransferOperation
	RawObjects []RawBatchObject
	Transfers  []string
	RefName    string
	HashAlgo   string
}

// DecodeBatchRequest strictly decodes an inbound HTTP batch request, accepting
// arbitrary member order, unknown members, absent or null `ref`, absent
// `transfers` (`["basic"]`), and absent `hash_algo` (`"sha256"`), while
// rejecting invalid field types and duplicate known members.
func DecodeBatchRequest(raw []byte) (ParsedBatchRequest, error) {
	fail := func(reason string) (ParsedBatchRequest, error) {
		return ParsedBatchRequest{}, &lfs.InvalidOptionsError{
			Op:     "decode-batch-request",
			Reason: reason,
		}
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return fail("empty batch request JSON")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()

	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return fail("batch request root must be a JSON object")
	}

	var out ParsedBatchRequest
	seen := make(map[string]bool, 5)
	for dec.More() {
		kTok, kErr := dec.Token()
		key, ok := kTok.(string)
		if kErr != nil || !ok {
			return fail("malformed key in batch request")
		}
		switch key {
		case "operation", "objects", "transfers", "ref", "hash_algo":
			if seen[key] {
				return fail(fmt.Sprintf("duplicate known member %q in batch request", key))
			}
			seen[key] = true
		}

		switch key {
		case "operation":
			s, sErr := decodeStrictString(dec)
			if sErr != nil {
				return fail("operation must be a string")
			}
			op := lfs.TransferOperation(s)
			if !op.ValidDirection() {
				return fail(fmt.Sprintf("unsupported batch operation %q", lfs.RedactDiagnostic(s)))
			}
			out.Operation = op
		case "objects":
			objs, oErr := decodeRawBatchObjects(dec)
			if oErr != nil {
				return fail(oErr.Error())
			}
			out.RawObjects = objs
		case "transfers":
			trs, tErr := decodeStrictStringArray(dec)
			if tErr != nil {
				return fail(tErr.Error())
			}
			out.Transfers = trs
		case "ref":
			refName, rErr := decodeOptionalRefObject(dec)
			if rErr != nil {
				return fail(rErr.Error())
			}
			out.RefName = refName
		case "hash_algo":
			s, sErr := decodeStrictString(dec)
			if sErr != nil || s == "" {
				return fail("hash_algo must be a non-empty string")
			}
			out.HashAlgo = s
		default:
			var ignored json.RawMessage
			if err := dec.Decode(&ignored); err != nil {
				return fail("malformed unknown member in batch request")
			}
		}
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return fail("unterminated batch request JSON object")
	}
	if _, extraErr := dec.Token(); !errors.Is(extraErr, io.EOF) {
		return fail("unexpected trailing data after batch request JSON")
	}
	if !seen["operation"] || !seen["objects"] {
		return fail("batch request requires operation and objects")
	}
	if !seen["transfers"] || len(out.Transfers) == 0 {
		out.Transfers = []string{"basic"}
	}
	if !seen["hash_algo"] {
		out.HashAlgo = "sha256"
	}
	return out, nil
}

func decodeStrictString(dec *json.Decoder) (string, error) {
	tok, err := dec.Token()
	if err != nil {
		return "", err
	}
	s, ok := tok.(string)
	if !ok {
		return "", errors.New("expected JSON string")
	}
	return s, nil
}

func decodeStrictInt64(dec *json.Decoder) (int64, error) {
	tok, err := dec.Token()
	if err != nil {
		return 0, err
	}
	num, ok := tok.(json.Number)
	if !ok {
		return 0, errors.New("expected JSON integer")
	}
	return strconv.ParseInt(num.String(), 10, 64)
}

func decodeStrictBool(dec *json.Decoder) (bool, error) {
	tok, err := dec.Token()
	if err != nil {
		return false, err
	}
	b, ok := tok.(bool)
	if !ok {
		return false, errors.New("expected JSON boolean")
	}
	return b, nil
}

func decodeStrictStringArray(dec *json.Decoder) ([]string, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if tok == nil {
		return nil, nil
	}
	if tok != json.Delim('[') {
		return nil, errors.New("transfers must be a JSON array")
	}
	var out []string
	for dec.More() {
		s, sErr := decodeStrictString(dec)
		if sErr != nil || s == "" {
			return nil, errors.New("transfers elements must be non-empty strings")
		}
		out = append(out, s)
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim(']') {
		return nil, errors.New("unterminated transfers array")
	}
	return out, nil
}

func decodeOptionalRefObject(dec *json.Decoder) (string, error) {
	tok, err := dec.Token()
	if err != nil {
		return "", err
	}
	if tok == nil {
		return "", nil
	}
	if tok != json.Delim('{') {
		return "", errors.New("ref must be null or a JSON object")
	}
	var name string
	seenName := false
	for dec.More() {
		kTok, kErr := dec.Token()
		k, ok := kTok.(string)
		if kErr != nil || !ok {
			return "", errors.New("invalid key in ref object")
		}
		if k == "name" {
			if seenName {
				return "", errors.New("duplicate name member in ref object")
			}
			seenName = true
			s, sErr := decodeStrictString(dec)
			if sErr != nil {
				return "", errors.New("ref.name must be a string")
			}
			name = s
		} else {
			var ignored json.RawMessage
			if err := dec.Decode(&ignored); err != nil {
				return "", errors.New("malformed unknown member in ref object")
			}
		}
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return "", errors.New("unterminated ref object")
	}
	if !seenName {
		return "", errors.New("ref object missing required name string")
	}
	return name, nil
}

func decodeRawBatchObjects(dec *json.Decoder) ([]RawBatchObject, error) {
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('[') {
		return nil, errors.New("objects must be a JSON array")
	}
	var out []RawBatchObject
	for dec.More() {
		oTok, oErr := dec.Token()
		if oErr != nil || oTok != json.Delim('{') {
			return nil, errors.New("objects element must be a JSON object")
		}
		var item RawBatchObject
		seenOID := false
		seenSize := false
		for dec.More() {
			kTok, kErr := dec.Token()
			k, ok := kTok.(string)
			if kErr != nil || !ok {
				return nil, errors.New("invalid key in objects element")
			}
			switch k {
			case "oid":
				if seenOID {
					return nil, errors.New("duplicate oid in objects element")
				}
				seenOID = true
				s, sErr := decodeStrictString(dec)
				if sErr != nil {
					return nil, errors.New("oid must be a string")
				}
				item.OID = s
			case "size":
				if seenSize {
					return nil, errors.New("duplicate size in objects element")
				}
				seenSize = true
				v, iErr := decodeStrictInt64(dec)
				if iErr != nil || v < 0 {
					return nil, errors.New("size must be a non-negative 64-bit integer")
				}
				item.Size = v
			default:
				var ignored json.RawMessage
				if err := dec.Decode(&ignored); err != nil {
					return nil, errors.New("malformed unknown member in objects element")
				}
			}
		}
		endTok, err := dec.Token()
		if err != nil || endTok != json.Delim('}') {
			return nil, errors.New("unterminated objects element")
		}
		if !seenOID || !seenSize {
			return nil, errors.New("objects element requires both oid and size")
		}
		out = append(out, item)
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim(']') {
		return nil, errors.New("unterminated objects array")
	}
	return out, nil
}

// WireActionSpec configures [NewWireAction].
type WireActionSpec struct {
	Href      string
	Header    map[string]string
	ExpiresIn opt.Val[int64]
	ExpiresAt time.Time
}

// WireAction represents a validated HTTP batch action (`download`, `upload`, or
// `verify`).
type WireAction struct {
	Href         string
	header       map[string]string
	ExpiresIn    opt.Val[int64]
	RawExpiresAt string
	ExpiresAt    time.Time
	HasExpiry    bool
}

// NewWireAction constructs a [WireAction] cloning any supplied headers.
func NewWireAction(spec WireActionSpec) WireAction {
	var rawExp string
	hasExp := spec.ExpiresIn.IsSet()
	if !spec.ExpiresAt.IsZero() {
		rawExp = spec.ExpiresAt.UTC().Format(time.RFC3339Nano)
		hasExp = true
	}
	return WireAction{
		Href:         spec.Href,
		header:       maps.Clone(spec.Header),
		ExpiresIn:    spec.ExpiresIn,
		RawExpiresAt: rawExp,
		ExpiresAt:    spec.ExpiresAt,
		HasExpiry:    hasExp,
	}
}

// Header returns a copy of the action's HTTP headers.
func (a WireAction) Header() map[string]string {
	if len(a.header) == 0 {
		return nil
	}
	return maps.Clone(a.header)
}

// ExpiredAt reports whether a has an advertised expiration at or before now.
func (a WireAction) ExpiredAt(now time.Time) bool {
	if !a.HasExpiry {
		return false
	}
	return !a.ExpiresAt.After(now)
}

// Secrets returns all secret header values carried by a for diagnostic scrubbing.
func (a WireAction) Secrets() []string {
	if len(a.header) == 0 {
		return nil
	}
	out := make([]string, 0, len(a.header))
	for _, v := range a.header {
		if v != "" {
			out = append(out, v)
		}
	}
	return out
}

// String formats a with URL and header secrets redacted.
func (a WireAction) String() string {
	return fmt.Sprintf("WireAction{href=%q, headers=%d, hasExpiry=%v}", lfs.RedactEndpoint(a.Href), len(a.header), a.HasExpiry)
}

// GoString formats a with secrets redacted.
func (a WireAction) GoString() string { return a.String() }

// Format implements [fmt.Formatter] with secrets redacted.
func (a WireAction) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, a.String()) }

// BatchObjectError represents a per-object `{code, message}` error inside an
// HTTP 200 batch response.
type BatchObjectError struct {
	Code    int
	Message string
}

// BatchResponseObject represents one object entry inside a [BatchResponse].
type BatchResponseObject struct {
	OID           string
	Pair          lfs.PayloadPair
	HasValidPair  bool
	Authenticated opt.Toggle
	Actions       map[string]WireAction
	Error         *BatchObjectError
}

// BatchResponse represents an HTTP 200 LFS batch response.
type BatchResponse struct {
	Transfer string
	HashAlgo string
	Objects  []BatchResponseObject
}

// EncodeBatchResponse encodes resp as compact UTF-8 JSON.
func EncodeBatchResponse(resp BatchResponse) ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	wrote := false
	sep := func() {
		if wrote {
			buf.WriteByte(',')
		}
		wrote = true
	}
	if resp.Transfer != "" {
		sep()
		buf.WriteString(`"transfer":`)
		tb, _ := json.Marshal(resp.Transfer)
		buf.Write(tb)
	}
	if resp.HashAlgo != "" {
		sep()
		buf.WriteString(`"hash_algo":`)
		hb, _ := json.Marshal(resp.HashAlgo)
		buf.Write(hb)
	}
	sep()
	buf.WriteString(`"objects":[`)
	for i, obj := range resp.Objects {
		if i > 0 {
			buf.WriteByte(',')
		}
		oidStr := obj.OID
		sz := obj.Pair.Size
		if obj.Pair.OID.IsSet() {
			oidStr = obj.Pair.OID.Hex()
		}
		buf.WriteString(`{"oid":`)
		ob, _ := json.Marshal(oidStr)
		buf.Write(ob)
		buf.WriteString(`,"size":`)
		buf.WriteString(strconv.FormatInt(sz, 10))
		if auth, ok := obj.Authenticated.Get(); ok {
			if auth {
				buf.WriteString(`,"authenticated":true`)
			} else {
				buf.WriteString(`,"authenticated":false`)
			}
		}
		if len(obj.Actions) > 0 {
			buf.WriteString(`,"actions":{`)
			names := slices.Sorted(maps.Keys(obj.Actions))
			for j, name := range names {
				if j > 0 {
					buf.WriteByte(',')
				}
				act := obj.Actions[name]
				nb, _ := json.Marshal(name)
				buf.Write(nb)
				buf.WriteString(`:{"href":`)
				hb, _ := json.Marshal(act.Href)
				buf.Write(hb)
				if len(act.header) > 0 {
					buf.WriteString(`,"header":{`)
					hKeys := slices.Sorted(maps.Keys(act.header))
					for m, hk := range hKeys {
						if m > 0 {
							buf.WriteByte(',')
						}
						kb, _ := json.Marshal(hk)
						vb, _ := json.Marshal(act.header[hk])
						buf.Write(kb)
						buf.WriteByte(':')
						buf.Write(vb)
					}
					buf.WriteByte('}')
				}
				if expIn, ok := act.ExpiresIn.Get(); ok {
					buf.WriteString(`,"expires_in":`)
					buf.WriteString(strconv.FormatInt(expIn, 10))
				}
				if act.RawExpiresAt != "" {
					buf.WriteString(`,"expires_at":`)
					eb, _ := json.Marshal(act.RawExpiresAt)
					buf.Write(eb)
				} else if !act.ExpiresAt.IsZero() && !act.ExpiresIn.IsSet() {
					buf.WriteString(`,"expires_at":`)
					eb, _ := json.Marshal(act.ExpiresAt.UTC().Format(time.RFC3339Nano))
					buf.Write(eb)
				}
				buf.WriteByte('}')
			}
			buf.WriteByte('}')
		}
		if obj.Error != nil {
			buf.WriteString(`,"error":{"code":`)
			buf.WriteString(strconv.Itoa(obj.Error.Code))
			buf.WriteString(`,"message":`)
			eb, _ := json.Marshal(obj.Error.Message)
			buf.Write(eb)
			buf.WriteByte('}')
		}
		buf.WriteByte('}')
	}
	buf.WriteString(`]}`)
	return buf.Bytes(), nil
}

// DecodeBatchResponse strictly decodes an HTTP 200 batch response, rejecting
// duplicate known JSON members, invalid field types, malformed headers, and
// out-of-range `expires_in` values as [*lfs.EndpointUnavailableError].
func DecodeBatchResponse(raw []byte, endpoint string, now time.Time) (BatchResponse, error) {
	endpoint = lfs.RedactEndpoint(endpoint)
	fail := func(reason string, cause error) (BatchResponse, error) {
		return BatchResponse{}, &lfs.EndpointUnavailableError{
			Op:       "decode-batch-response",
			Endpoint: endpoint,
			Reason:   reason,
			Cause:    credential.RedactError(cause),
		}
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return fail("empty batch response JSON", nil)
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()

	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return fail("batch response root must be a JSON object", err)
	}

	var out BatchResponse
	seenTop := make(map[string]bool, 4)
	for dec.More() {
		kTok, kErr := dec.Token()
		k, ok := kTok.(string)
		if kErr != nil || !ok {
			return fail("invalid key in batch response", kErr)
		}
		switch k {
		case "transfer", "objects", "hash_algo", "message":
			if seenTop[k] {
				return fail(fmt.Sprintf("duplicate known member %q in batch response", k), nil)
			}
			seenTop[k] = true
		}

		switch k {
		case "transfer":
			s, sErr := decodeStrictString(dec)
			if sErr != nil {
				return fail("transfer must be a string", sErr)
			}
			out.Transfer = s
		case "hash_algo":
			s, sErr := decodeStrictString(dec)
			if sErr != nil || s == "" {
				return fail("hash_algo must be a non-empty string", sErr)
			}
			out.HashAlgo = s
		case "objects":
			objs, oErr := decodeBatchResponseObjects(dec, endpoint, now)
			if oErr != nil {
				return BatchResponse{}, oErr
			}
			out.Objects = objs
		default:
			var ignored json.RawMessage
			if err := dec.Decode(&ignored); err != nil {
				return fail("malformed unknown member in batch response", err)
			}
		}
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return fail("unterminated batch response JSON object", err)
	}
	if _, extraErr := dec.Token(); !errors.Is(extraErr, io.EOF) {
		return fail("unexpected trailing data after batch response JSON", nil)
	}
	if !seenTop["objects"] {
		return fail("batch response missing required objects array", nil)
	}
	if out.Transfer == "" {
		out.Transfer = "basic"
	}
	if out.HashAlgo == "" {
		out.HashAlgo = "sha256"
	}
	return out, nil
}

func decodeBatchResponseObjects(dec *json.Decoder, endpoint string, now time.Time) ([]BatchResponseObject, error) {
	fail := func(reason string) ([]BatchResponseObject, error) {
		return nil, &lfs.EndpointUnavailableError{
			Op:       "decode-batch-response",
			Endpoint: endpoint,
			Reason:   reason,
		}
	}
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('[') {
		return fail("batch response objects must be a JSON array")
	}
	var objs []BatchResponseObject
	for dec.More() {
		oTok, oErr := dec.Token()
		if oErr != nil || oTok != json.Delim('{') {
			return fail("batch response objects element must be a JSON object")
		}
		var item BatchResponseObject
		seen := make(map[string]bool, 5)
		var sz int64
		for dec.More() {
			kTok, kErr := dec.Token()
			k, ok := kTok.(string)
			if kErr != nil || !ok {
				return fail("invalid key in batch response object")
			}
			switch k {
			case "oid", "size", "authenticated", "actions", "error":
				if seen[k] {
					return fail(fmt.Sprintf("duplicate known member %q in batch response object", k))
				}
				seen[k] = true
			}
			switch k {
			case "oid":
				s, sErr := decodeStrictString(dec)
				if sErr != nil {
					return fail("batch response object oid must be a string")
				}
				item.OID = s
			case "size":
				v, iErr := decodeStrictInt64(dec)
				if iErr != nil || v < 0 {
					return fail("batch response object size must be a non-negative 64-bit integer")
				}
				sz = v
			case "authenticated":
				b, bErr := decodeStrictBool(dec)
				if bErr != nil {
					return fail("batch response object authenticated must be a boolean")
				}
				item.Authenticated = opt.ToggleOf(b)
			case "actions":
				acts, aErr := decodeWireActionsMap(dec, endpoint, now)
				if aErr != nil {
					return nil, aErr
				}
				item.Actions = acts
			case "error":
				objErr, eErr := decodeBatchObjectError(dec, endpoint)
				if eErr != nil {
					return nil, eErr
				}
				item.Error = objErr
			default:
				var ignored json.RawMessage
				if err := dec.Decode(&ignored); err != nil {
					return fail("malformed unknown member in batch response object")
				}
			}
		}
		endTok, err := dec.Token()
		if err != nil || endTok != json.Delim('}') {
			return fail("unterminated batch response object")
		}
		if !seen["oid"] || !seen["size"] {
			return fail("batch response object requires oid and size")
		}
		item.Pair.Size = sz
		if parsedOID, pErr := lfs.ParseOID(item.OID); pErr == nil {
			item.Pair.OID = parsedOID
			item.HasValidPair = sz <= lfs.MaxPayloadHashDomainBytes
		}
		objs = append(objs, item)
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim(']') {
		return fail("unterminated batch response objects array")
	}
	return objs, nil
}

func decodeWireActionsMap(dec *json.Decoder, endpoint string, now time.Time) (map[string]WireAction, error) {
	fail := func(reason string) (map[string]WireAction, error) {
		return nil, &lfs.EndpointUnavailableError{
			Op:       "decode-batch-response",
			Endpoint: endpoint,
			Reason:   reason,
		}
	}
	tok, err := dec.Token()
	if err != nil {
		return fail("malformed actions field")
	}
	if tok == nil {
		return nil, nil
	}
	if tok != json.Delim('{') {
		return fail("actions must be null or a JSON object")
	}
	out := make(map[string]WireAction)
	for dec.More() {
		kTok, kErr := dec.Token()
		actName, ok := kTok.(string)
		if kErr != nil || !ok || actName == "" {
			return fail("invalid action key in actions object")
		}
		if _, dup := out[actName]; dup {
			return fail(fmt.Sprintf("duplicate action %q in actions object", lfs.RedactDiagnostic(actName)))
		}
		act, aErr := decodeSingleWireAction(dec, endpoint, now)
		if aErr != nil {
			return nil, aErr
		}
		out[actName] = act
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return fail("unterminated actions object")
	}
	return out, nil
}

func decodeSingleWireAction(dec *json.Decoder, endpoint string, now time.Time) (WireAction, error) {
	fail := func(reason string) (WireAction, error) {
		return WireAction{}, &lfs.EndpointUnavailableError{
			Op:       "decode-batch-response",
			Endpoint: endpoint,
			Reason:   reason,
		}
	}
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return fail("action value must be a JSON object")
	}
	var act WireAction
	seen := make(map[string]bool, 4)
	for dec.More() {
		kTok, kErr := dec.Token()
		k, ok := kTok.(string)
		if kErr != nil || !ok {
			return fail("invalid key in action object")
		}
		switch k {
		case "href", "header", "expires_in", "expires_at":
			if seen[k] {
				return fail(fmt.Sprintf("duplicate known member %q in action object", k))
			}
			seen[k] = true
		}
		switch k {
		case "href":
			s, sErr := decodeStrictString(dec)
			if sErr != nil || s == "" {
				return fail("action href must be a non-empty string")
			}
			act.Href = s
		case "header":
			hdrs, hErr := decodeActionHeaderMap(dec, endpoint)
			if hErr != nil {
				return WireAction{}, hErr
			}
			act.header = hdrs
		case "expires_in":
			v, iErr := decodeStrictInt64(dec)
			if iErr != nil {
				return fail("action expires_in must be an integer")
			}
			act.ExpiresIn = opt.Of(v)
		case "expires_at":
			s, sErr := decodeStrictString(dec)
			if sErr != nil {
				return fail("action expires_at must be a string")
			}
			act.RawExpiresAt = s
		default:
			var ignored json.RawMessage
			if err := dec.Decode(&ignored); err != nil {
				return fail("malformed unknown member in action object")
			}
		}
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return fail("unterminated action object")
	}
	if !seen["href"] {
		return fail("action object missing required href")
	}
	if err := lfs.ValidateActionHeaders("decode-batch-response", act.Href, act.header); err != nil {
		return WireAction{}, err
	}
	effNow := now
	if effNow.IsZero() && (act.ExpiresIn.IsSet() || act.RawExpiresAt != "") {
		effNow = time.Now().UTC()
	}
	expAt, hasExp, expErr := lfs.ResolveActionExpiry("decode-batch-response", act.Href, effNow, act.ExpiresIn, act.RawExpiresAt)
	if expErr != nil {
		return WireAction{}, expErr
	}
	act.ExpiresAt = expAt
	act.HasExpiry = hasExp
	return act, nil
}

func decodeActionHeaderMap(dec *json.Decoder, endpoint string) (map[string]string, error) {
	fail := func(reason string) (map[string]string, error) {
		return nil, &lfs.EndpointUnavailableError{
			Op:       "decode-batch-response",
			Endpoint: endpoint,
			Reason:   reason,
		}
	}
	tok, err := dec.Token()
	if err != nil {
		return fail("malformed action header map")
	}
	if tok == nil {
		return nil, nil
	}
	if tok != json.Delim('{') {
		return fail("action header must be null or a JSON object")
	}
	m := make(map[string]string)
	for dec.More() {
		kTok, kErr := dec.Token()
		k, ok := kTok.(string)
		if kErr != nil || !ok {
			return fail("invalid key in action header map")
		}
		if _, dup := m[k]; dup {
			return fail(fmt.Sprintf("duplicate header key %q in action header map", lfs.RedactDiagnostic(k)))
		}
		v, vErr := decodeStrictString(dec)
		if vErr != nil {
			return fail(fmt.Sprintf("header %q value must be a string", lfs.RedactDiagnostic(k)))
		}
		m[k] = v
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return fail("unterminated action header map")
	}
	return m, nil
}

func decodeBatchObjectError(dec *json.Decoder, endpoint string) (*BatchObjectError, error) {
	fail := func(reason string) (*BatchObjectError, error) {
		return nil, &lfs.EndpointUnavailableError{
			Op:       "decode-batch-response",
			Endpoint: endpoint,
			Reason:   reason,
		}
	}
	tok, err := dec.Token()
	if err != nil {
		return fail("malformed object error field")
	}
	if tok == nil {
		return nil, nil
	}
	if tok != json.Delim('{') {
		return fail("object error must be null or a JSON object")
	}
	var out BatchObjectError
	seenCode := false
	seenMsg := false
	for dec.More() {
		kTok, kErr := dec.Token()
		k, ok := kTok.(string)
		if kErr != nil || !ok {
			return fail("invalid key in object error")
		}
		switch k {
		case "code":
			if seenCode {
				return fail("duplicate code in object error")
			}
			seenCode = true
			v, iErr := decodeStrictInt64(dec)
			if iErr != nil || v < 100 || v > 999 {
				return fail("object error code must be an HTTP status integer")
			}
			out.Code = int(v)
		case "message":
			if seenMsg {
				return fail("duplicate message in object error")
			}
			seenMsg = true
			s, sErr := decodeStrictString(dec)
			if sErr != nil {
				return fail("object error message must be a string")
			}
			out.Message = lfs.RedactDiagnostic(s)
		default:
			var ignored json.RawMessage
			if err := dec.Decode(&ignored); err != nil {
				return fail("malformed unknown member in object error")
			}
		}
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return fail("unterminated object error")
	}
	if !seenCode || !seenMsg {
		return fail("object error requires integer code and string message")
	}
	return &out, nil
}

// ValidateAndMatchBatchResponse validates `resp.HashAlgo`, adapter selection
// against `offeredAdapters`, exact `(OID, Size)` correspondence against
// `requested` independent of response order, and download/upload action
// invariants before any action is accepted.
func ValidateAndMatchBatchResponse(
	op lfs.TransferOperation,
	requested []lfs.PayloadPair,
	offeredAdapters []string,
	resp BatchResponse,
	endpoint string,
) (selectedAdapter string, matched []BatchResponseObject, err error) {
	endpoint = lfs.RedactEndpoint(endpoint)
	if resp.HashAlgo != "" && resp.HashAlgo != "sha256" {
		return "", nil, &lfs.EndpointUnavailableError{
			Op:       "batch-validate",
			Endpoint: endpoint,
			Reason:   fmt.Sprintf("unsupported batch response hash_algo %q", lfs.RedactDiagnostic(resp.HashAlgo)),
		}
	}

	adapter := resp.Transfer
	if adapter == "" {
		adapter = "basic"
	}
	offered := offeredAdapters
	if len(offered) == 0 {
		offered = []string{"basic"}
	}
	if !slices.Contains(offered, adapter) {
		return "", nil, &lfs.EndpointUnavailableError{
			Op:       "batch-validate",
			Endpoint: endpoint,
			Adapter:  adapter,
			Reason:   fmt.Sprintf("server selected unoffered or unsupported transfer adapter %q", lfs.RedactDiagnostic(adapter)),
		}
	}

	dedup, vErr := lfs.ValidateBatchPairs("batch-validate", requested)
	if vErr != nil {
		return "", nil, vErr
	}

	indexByPair := make(map[lfs.PayloadPair]int, len(dedup))
	for i, p := range dedup {
		indexByPair[p] = i
	}
	matched = make([]BatchResponseObject, len(dedup))
	seen := make([]bool, len(dedup))

	for _, obj := range resp.Objects {
		if !obj.HasValidPair {
			return "", nil, &lfs.EndpointUnavailableError{
				Op:       "batch-validate",
				Endpoint: endpoint,
				Reason:   "batch response contained invalid oid or out-of-domain size",
			}
		}
		idx, wanted := indexByPair[obj.Pair]
		if !wanted {
			return "", nil, &lfs.EndpointUnavailableError{
				Op:       "batch-validate",
				Endpoint: endpoint,
				Reason:   fmt.Sprintf("unsolicited or mismatched batch answer for %s:%d", obj.Pair.OID.Hex(), obj.Pair.Size),
			}
		}
		if seen[idx] {
			return "", nil, &lfs.EndpointUnavailableError{
				Op:       "batch-validate",
				Endpoint: endpoint,
				Reason:   fmt.Sprintf("duplicate batch answer for %s:%d", obj.Pair.OID.Hex(), obj.Pair.Size),
			}
		}

		// Check per-direction action invariants before accepting any action!
		if obj.Error != nil && len(obj.Actions) > 0 {
			return "", nil, &lfs.EndpointUnavailableError{
				Op:       "batch-validate",
				Endpoint: endpoint,
				Reason:   "batch response object cannot contain both actions and error",
			}
		}
		if obj.Error == nil {
			switch op {
			case lfs.TransferDownload:
				if _, hasDL := obj.Actions["download"]; !hasDL {
					return "", nil, &lfs.EndpointUnavailableError{
						Op:       "batch-validate",
						Endpoint: endpoint,
						Reason:   "download batch answer omitted required download action without an error",
					}
				}
			case lfs.TransferUpload:
				if len(obj.Actions) > 0 {
					if _, hasUp := obj.Actions["upload"]; !hasUp {
						return "", nil, &lfs.EndpointUnavailableError{
							Op:       "batch-validate",
							Endpoint: endpoint,
							Reason:   "non-empty upload batch actions omitted required upload action",
						}
					}
				}
			}
		}

		seen[idx] = true
		matched[idx] = obj
	}

	for i, ok := range seen {
		if !ok {
			return "", nil, &lfs.EndpointUnavailableError{
				Op:       "batch-validate",
				Endpoint: endpoint,
				Reason:   fmt.Sprintf("batch response omitted requested object %s:%d", dedup[i].OID.Hex(), dedup[i].Size),
			}
		}
	}

	return adapter, matched, nil
}

// EncodeVerifyPayload encodes compact JSON `{"oid":"<hex>","size":<int>}` in
// exact order without terminal LF.
func EncodeVerifyPayload(pair lfs.PayloadPair) ([]byte, error) {
	if err := pair.ValidateForStorage("encode-verify"); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.WriteString(`{"oid":"`)
	buf.WriteString(pair.OID.Hex())
	buf.WriteString(`","size":`)
	buf.WriteString(strconv.FormatInt(pair.Size, 10))
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// DecodeVerifyPayload strictly decodes a `POST .../verify` JSON body
// (`{oid, size}`, rejecting duplicate known members and invalid types).
func DecodeVerifyPayload(raw []byte) (lfs.PayloadPair, error) {
	fail := func(reason string) (lfs.PayloadPair, error) {
		return lfs.PayloadPair{}, &lfs.InvalidOptionsError{
			Op:     "decode-verify",
			Reason: reason,
		}
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return fail("empty verify JSON body")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return fail("verify JSON root must be an object")
	}
	var oidStr string
	var sz int64
	seenOID := false
	seenSize := false
	for dec.More() {
		kTok, kErr := dec.Token()
		k, ok := kTok.(string)
		if kErr != nil || !ok {
			return fail("invalid key in verify JSON")
		}
		switch k {
		case "oid":
			if seenOID {
				return fail("duplicate oid in verify JSON")
			}
			seenOID = true
			s, sErr := decodeStrictString(dec)
			if sErr != nil {
				return fail("verify oid must be a string")
			}
			oidStr = s
		case "size":
			if seenSize {
				return fail("duplicate size in verify JSON")
			}
			seenSize = true
			v, iErr := decodeStrictInt64(dec)
			if iErr != nil || v < 0 {
				return fail("verify size must be a non-negative 64-bit integer")
			}
			sz = v
		default:
			var ignored json.RawMessage
			if err := dec.Decode(&ignored); err != nil {
				return fail("malformed unknown member in verify JSON")
			}
		}
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return fail("unterminated verify JSON object")
	}
	if _, extraErr := dec.Token(); !errors.Is(extraErr, io.EOF) {
		return fail("unexpected trailing data after verify JSON")
	}
	if !seenOID || !seenSize {
		return fail("verify JSON requires oid and size")
	}
	oid, oErr := lfs.ParseOID(oidStr)
	if oErr != nil {
		return fail("invalid verify oid")
	}
	pair := lfs.PayloadPair{OID: oid, Size: sz}
	if err := pair.ValidateForStorage("decode-verify"); err != nil {
		return lfs.PayloadPair{}, err
	}
	return pair, nil
}

// APIErrorBody represents the LFS JSON error body `{message, request_id,
// documentation_url}` without an `objects` array.
//
// `DocumentationURL` is treated strictly as data and never automatically
// opened.
type APIErrorBody struct {
	Message          string
	RequestID        string
	DocumentationURL string
}

// EncodeAPIErrorBody encodes b as compact UTF-8 JSON without an `objects`
// array.
func EncodeAPIErrorBody(b APIErrorBody) []byte {
	var buf bytes.Buffer
	buf.WriteString(`{"message":`)
	mb, _ := json.Marshal(b.Message)
	buf.Write(mb)
	if b.RequestID != "" {
		buf.WriteString(`,"request_id":`)
		rb, _ := json.Marshal(b.RequestID)
		buf.Write(rb)
	}
	if b.DocumentationURL != "" {
		buf.WriteString(`,"documentation_url":`)
		db, _ := json.Marshal(b.DocumentationURL)
		buf.Write(db)
	}
	buf.WriteByte('}')
	return buf.Bytes()
}

// DecodeAPIErrorBody parses an optional LFS JSON error body, redacting all
// extracted diagnostic fields and rejecting bodies containing an `objects`
// array when `forbidObjects` is true.
func DecodeAPIErrorBody(raw []byte, forbidObjects bool) (APIErrorBody, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return APIErrorBody{}, false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return APIErrorBody{}, false
	}
	var out APIErrorBody
	seenKnown := make(map[string]bool, 4)
	hasMessage := false
	for dec.More() {
		kTok, kErr := dec.Token()
		k, ok := kTok.(string)
		if kErr != nil || !ok {
			return APIErrorBody{}, false
		}
		if forbidObjects && k == "objects" {
			return APIErrorBody{}, false
		}
		switch k {
		case "message", "request_id", "documentation_url":
			if seenKnown[k] {
				return APIErrorBody{}, false
			}
			seenKnown[k] = true
			var s string
			if err := dec.Decode(&s); err != nil {
				return APIErrorBody{}, false
			}
			switch k {
			case "message":
				out.Message = lfs.RedactDiagnostic(s)
				hasMessage = true
			case "request_id":
				out.RequestID = lfs.RedactDiagnostic(s)
			case "documentation_url":
				out.DocumentationURL = lfs.RedactEndpoint(s)
			}
		default:
			var ignored json.RawMessage
			if err := dec.Decode(&ignored); err != nil {
				return APIErrorBody{}, false
			}
		}
	}
	endTok, err := dec.Token()
	if err != nil || endTok != json.Delim('}') {
		return APIErrorBody{}, false
	}
	if _, extraErr := dec.Token(); !errors.Is(extraErr, io.EOF) {
		return APIErrorBody{}, false
	}
	return out, hasMessage
}
