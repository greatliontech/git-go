package http

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/greatliontech/git-go/credential"
	"github.com/greatliontech/git-go/lfs"
)

// EncodeCreateLockRequest encodes compact JSON `{"path":...}` (plus optional
// `"ref":{"name":...}`) without terminal LF.
func EncodeCreateLockRequest(path, refName string) ([]byte, error) {
	if err := lfs.ValidateLockPath(path); err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	buf.WriteString(`{"path":`)
	pb, _ := json.Marshal(path)
	buf.Write(pb)
	if refName != "" {
		buf.WriteString(`,"ref":{"name":`)
		rb, _ := json.Marshal(refName)
		buf.Write(rb)
		buf.WriteByte('}')
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// DecodeCreateLockRequest strictly decodes `POST /locks` JSON, rejecting
// duplicate known members and invalid types.
func DecodeCreateLockRequest(raw []byte) (path, refName string, err error) {
	fail := func(reason string) (string, string, error) {
		return "", "", &lfs.InvalidOptionsError{Op: "decode-lock-create", Reason: reason}
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return fail("empty lock create request JSON")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, tErr := dec.Token()
	if tErr != nil || tok != json.Delim('{') {
		return fail("lock create request root must be a JSON object")
	}
	seenPath := false
	seenRef := false
	for dec.More() {
		kTok, kErr := dec.Token()
		k, ok := kTok.(string)
		if kErr != nil || !ok {
			return fail("invalid key in lock create request")
		}
		switch k {
		case "path":
			if seenPath {
				return fail("duplicate path member in lock create request")
			}
			seenPath = true
			s, sErr := readJSONString(dec)
			if sErr != nil {
				return fail("path must be a string")
			}
			path = s
		case "ref":
			if seenRef {
				return fail("duplicate ref member in lock create request")
			}
			seenRef = true
			rn, rErr := readOptionalRef(dec)
			if rErr != nil {
				return fail(rErr.Error())
			}
			refName = rn
		default:
			var ignored json.RawMessage
			if err := dec.Decode(&ignored); err != nil {
				return fail("malformed unknown member in lock create request")
			}
		}
	}
	endTok, eErr := dec.Token()
	if eErr != nil || endTok != json.Delim('}') {
		return fail("unterminated lock create request JSON")
	}
	if _, extra := dec.Token(); !errors.Is(extra, io.EOF) {
		return fail("unexpected trailing data after lock create request JSON")
	}
	if !seenPath {
		return fail("lock create request requires path")
	}
	if vErr := lfs.ValidateLockPath(path); vErr != nil {
		return "", "", vErr
	}
	return path, refName, nil
}

// EncodeVerifyLocksRequest encodes compact JSON for `POST /locks/verify`
// (`cursor`, `limit`, and optional `ref`).
func EncodeVerifyLocksRequest(cursor string, limit int, refName string) ([]byte, error) {
	if limit < 0 {
		return nil, &lfs.InvalidOptionsError{Op: "encode-lock-verify", Option: "Limit", Reason: "Limit must be non-negative"}
	}
	var buf bytes.Buffer
	buf.WriteByte('{')
	wrote := false
	sep := func() {
		if wrote {
			buf.WriteByte(',')
		}
		wrote = true
	}
	if cursor != "" {
		sep()
		buf.WriteString(`"cursor":`)
		cb, _ := json.Marshal(cursor)
		buf.Write(cb)
	}
	if limit > 0 {
		sep()
		buf.WriteString(`"limit":`)
		buf.WriteString(strconv.Itoa(limit))
	}
	if refName != "" {
		sep()
		buf.WriteString(`"ref":{"name":`)
		rb, _ := json.Marshal(refName)
		buf.Write(rb)
		buf.WriteByte('}')
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// DecodeVerifyLocksRequest strictly decodes `POST /locks/verify` JSON.
func DecodeVerifyLocksRequest(raw []byte) (cursor string, limit int, refName string, err error) {
	fail := func(reason string) (string, int, string, error) {
		return "", 0, "", &lfs.InvalidOptionsError{Op: "decode-lock-verify", Reason: reason}
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", 0, "", nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.UseNumber()
	tok, tErr := dec.Token()
	if tErr != nil || tok != json.Delim('{') {
		return fail("lock verify request root must be a JSON object")
	}
	seen := make(map[string]bool, 3)
	for dec.More() {
		kTok, kErr := dec.Token()
		k, ok := kTok.(string)
		if kErr != nil || !ok {
			return fail("invalid key in lock verify request")
		}
		switch k {
		case "cursor", "limit", "ref":
			if seen[k] {
				return fail(fmt.Sprintf("duplicate %q member in lock verify request", k))
			}
			seen[k] = true
		}
		switch k {
		case "cursor":
			s, sErr := readJSONString(dec)
			if sErr != nil {
				return fail("cursor must be a string")
			}
			cursor = s
		case "limit":
			v, iErr := readJSONInt(dec)
			if iErr != nil || v < 0 {
				return fail("limit must be a non-negative integer")
			}
			limit = v
		case "ref":
			rn, rErr := readOptionalRef(dec)
			if rErr != nil {
				return fail(rErr.Error())
			}
			refName = rn
		default:
			var ignored json.RawMessage
			if err := dec.Decode(&ignored); err != nil {
				return fail("malformed unknown member in lock verify request")
			}
		}
	}
	endTok, eErr := dec.Token()
	if eErr != nil || endTok != json.Delim('}') {
		return fail("unterminated lock verify request JSON")
	}
	if _, extra := dec.Token(); !errors.Is(extra, io.EOF) {
		return fail("unexpected trailing data after lock verify request JSON")
	}
	return cursor, limit, refName, nil
}

// EncodeUnlockRequest encodes compact JSON for `POST /locks/<id>/unlock`
// (`force` and optional `ref`).
func EncodeUnlockRequest(force bool, refName string) []byte {
	var buf bytes.Buffer
	buf.WriteString(`{"force":`)
	if force {
		buf.WriteString("true")
	} else {
		buf.WriteString("false")
	}
	if refName != "" {
		buf.WriteString(`,"ref":{"name":`)
		rb, _ := json.Marshal(refName)
		buf.Write(rb)
		buf.WriteByte('}')
	}
	buf.WriteByte('}')
	return buf.Bytes()
}

// DecodeUnlockRequest strictly decodes `POST /locks/<id>/unlock` JSON.
func DecodeUnlockRequest(raw []byte) (force bool, refName string, err error) {
	fail := func(reason string) (bool, string, error) {
		return false, "", &lfs.InvalidOptionsError{Op: "decode-lock-unlock", Reason: reason}
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return false, "", nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, tErr := dec.Token()
	if tErr != nil || tok != json.Delim('{') {
		return fail("unlock request root must be a JSON object")
	}
	seen := make(map[string]bool, 2)
	for dec.More() {
		kTok, kErr := dec.Token()
		k, ok := kTok.(string)
		if kErr != nil || !ok {
			return fail("invalid key in unlock request")
		}
		switch k {
		case "force", "ref":
			if seen[k] {
				return fail(fmt.Sprintf("duplicate %q member in unlock request", k))
			}
			seen[k] = true
		}
		switch k {
		case "force":
			bTok, bErr := dec.Token()
			if bErr != nil {
				return fail("invalid force field")
			}
			if bTok != nil {
				b, isBool := bTok.(bool)
				if !isBool {
					return fail("force must be a boolean")
				}
				force = b
			}
		case "ref":
			rn, rErr := readOptionalRef(dec)
			if rErr != nil {
				return fail(rErr.Error())
			}
			refName = rn
		default:
			var ignored json.RawMessage
			if err := dec.Decode(&ignored); err != nil {
				return fail("malformed unknown member in unlock request")
			}
		}
	}
	endTok, eErr := dec.Token()
	if eErr != nil || endTok != json.Delim('}') {
		return fail("unterminated unlock request JSON")
	}
	if _, extra := dec.Token(); !errors.Is(extra, io.EOF) {
		return fail("unexpected trailing data after unlock request JSON")
	}
	return force, refName, nil
}

// EncodeSingleLockResponse encodes `{"lock":{...}}` (and optional `"message"`
// on 409 conflicts).
func EncodeSingleLockResponse(lk lfs.Lock, message string) []byte {
	var buf bytes.Buffer
	buf.WriteString(`{"lock":`)
	writeWireLockJSON(&buf, lk)
	if message != "" {
		buf.WriteString(`,"message":`)
		mb, _ := json.Marshal(message)
		buf.Write(mb)
	}
	buf.WriteByte('}')
	return buf.Bytes()
}

// DecodeSingleLockResponse strictly decodes `{"lock":{...},"message":...}` from
// a 201 create, 200 unlock, or 409 conflict reply.
func DecodeSingleLockResponse(raw []byte, endpoint string) (lk lfs.Lock, hasLock bool, message string, err error) {
	endpoint = lfs.RedactEndpoint(endpoint)
	fail := func(reason string) (lfs.Lock, bool, string, error) {
		return lfs.Lock{}, false, "", &lfs.EndpointUnavailableError{
			Op:       "decode-lock-response",
			Endpoint: endpoint,
			Reason:   reason,
		}
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return fail("empty lock response JSON")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, tErr := dec.Token()
	if tErr != nil || tok != json.Delim('{') {
		return fail("lock response root must be a JSON object")
	}
	seen := make(map[string]bool, 2)
	for dec.More() {
		kTok, kErr := dec.Token()
		k, ok := kTok.(string)
		if kErr != nil || !ok {
			return fail("invalid key in lock response")
		}
		switch k {
		case "lock", "message":
			if seen[k] {
				return fail(fmt.Sprintf("duplicate %q member in lock response", k))
			}
			seen[k] = true
		}
		switch k {
		case "lock":
			parsed, present, lErr := decodeWireLock(dec, endpoint)
			if lErr != nil {
				return lfs.Lock{}, false, "", lErr
			}
			lk = parsed
			hasLock = present
		case "message":
			s, sErr := readJSONString(dec)
			if sErr != nil {
				return fail("message must be a string")
			}
			message = lfs.RedactDiagnostic(s)
		default:
			var ignored json.RawMessage
			if err := dec.Decode(&ignored); err != nil {
				return fail("malformed unknown member in lock response")
			}
		}
	}
	endTok, eErr := dec.Token()
	if eErr != nil || endTok != json.Delim('}') {
		return fail("unterminated lock response JSON")
	}
	if _, extra := dec.Token(); !errors.Is(extra, io.EOF) {
		return fail("unexpected trailing data after lock response JSON")
	}
	return lk, hasLock, message, nil
}

// EncodeListLocksResponse encodes `{"locks":[...],"next_cursor":...}`, always
// emitting `"locks":[]` when empty.
func EncodeListLocksResponse(locks []lfs.Lock, nextCursor string) []byte {
	var buf bytes.Buffer
	buf.WriteString(`{"locks":[`)
	for i, lk := range locks {
		if i > 0 {
			buf.WriteByte(',')
		}
		writeWireLockJSON(&buf, lk)
	}
	buf.WriteByte(']')
	if nextCursor != "" {
		buf.WriteString(`,"next_cursor":`)
		cb, _ := json.Marshal(nextCursor)
		buf.Write(cb)
	}
	buf.WriteByte('}')
	return buf.Bytes()
}

// DecodeListLocksResponse strictly decodes `GET /locks` JSON.
func DecodeListLocksResponse(raw []byte, endpoint string) (locks []lfs.Lock, nextCursor string, err error) {
	endpoint = lfs.RedactEndpoint(endpoint)
	fail := func(reason string) ([]lfs.Lock, string, error) {
		return nil, "", &lfs.EndpointUnavailableError{
			Op:       "decode-lock-list",
			Endpoint: endpoint,
			Reason:   reason,
		}
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return fail("empty lock list response JSON")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, tErr := dec.Token()
	if tErr != nil || tok != json.Delim('{') {
		return fail("lock list response root must be a JSON object")
	}
	seen := make(map[string]bool, 2)
	for dec.More() {
		kTok, kErr := dec.Token()
		k, ok := kTok.(string)
		if kErr != nil || !ok {
			return fail("invalid key in lock list response")
		}
		switch k {
		case "locks", "next_cursor":
			if seen[k] {
				return fail(fmt.Sprintf("duplicate %q member in lock list response", k))
			}
			seen[k] = true
		}
		switch k {
		case "locks":
			arr, aErr := decodeWireLockArray(dec, endpoint)
			if aErr != nil {
				return nil, "", aErr
			}
			locks = arr
		case "next_cursor":
			s, sErr := readOptionalJSONString(dec)
			if sErr != nil {
				return fail("next_cursor must be a string")
			}
			nextCursor = s
		default:
			var ignored json.RawMessage
			if err := dec.Decode(&ignored); err != nil {
				return fail("malformed unknown member in lock list response")
			}
		}
	}
	endTok, eErr := dec.Token()
	if eErr != nil || endTok != json.Delim('}') {
		return fail("unterminated lock list response JSON")
	}
	if _, extra := dec.Token(); !errors.Is(extra, io.EOF) {
		return fail("unexpected trailing data after lock list response JSON")
	}
	if !seen["locks"] {
		return fail("lock list response missing required locks array")
	}
	return locks, nextCursor, nil
}

// EncodeVerifyLocksResponse encodes
// `{"ours":[...],"theirs":[...],"next_cursor":...}`, ALWAYS emitting both
// `"ours"` and `"theirs"` arrays even when empty.
func EncodeVerifyLocksResponse(ours, theirs []lfs.Lock, nextCursor string) []byte {
	var buf bytes.Buffer
	buf.WriteString(`{"ours":[`)
	for i, lk := range ours {
		if i > 0 {
			buf.WriteByte(',')
		}
		writeWireLockJSON(&buf, lk)
	}
	buf.WriteString(`],"theirs":[`)
	for i, lk := range theirs {
		if i > 0 {
			buf.WriteByte(',')
		}
		writeWireLockJSON(&buf, lk)
	}
	buf.WriteByte(']')
	if nextCursor != "" {
		buf.WriteString(`,"next_cursor":`)
		cb, _ := json.Marshal(nextCursor)
		buf.Write(cb)
	}
	buf.WriteByte('}')
	return buf.Bytes()
}

// DecodeVerifyLocksResponse strictly decodes `POST /locks/verify` JSON,
// requiring both `"ours"` and `"theirs"` arrays.
func DecodeVerifyLocksResponse(raw []byte, endpoint string) (ours, theirs []lfs.Lock, nextCursor string, err error) {
	endpoint = lfs.RedactEndpoint(endpoint)
	fail := func(reason string) ([]lfs.Lock, []lfs.Lock, string, error) {
		return nil, nil, "", &lfs.EndpointUnavailableError{
			Op:       "decode-lock-verify",
			Endpoint: endpoint,
			Reason:   reason,
		}
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return fail("empty lock verify response JSON")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, tErr := dec.Token()
	if tErr != nil || tok != json.Delim('{') {
		return fail("lock verify response root must be a JSON object")
	}
	seen := make(map[string]bool, 3)
	for dec.More() {
		kTok, kErr := dec.Token()
		k, ok := kTok.(string)
		if kErr != nil || !ok {
			return fail("invalid key in lock verify response")
		}
		switch k {
		case "ours", "theirs", "next_cursor":
			if seen[k] {
				return fail(fmt.Sprintf("duplicate %q member in lock verify response", k))
			}
			seen[k] = true
		}
		switch k {
		case "ours":
			arr, aErr := decodeWireLockArray(dec, endpoint)
			if aErr != nil {
				return nil, nil, "", aErr
			}
			ours = arr
		case "theirs":
			arr, aErr := decodeWireLockArray(dec, endpoint)
			if aErr != nil {
				return nil, nil, "", aErr
			}
			theirs = arr
		case "next_cursor":
			s, sErr := readOptionalJSONString(dec)
			if sErr != nil {
				return fail("next_cursor must be a string")
			}
			nextCursor = s
		default:
			var ignored json.RawMessage
			if err := dec.Decode(&ignored); err != nil {
				return fail("malformed unknown member in lock verify response")
			}
		}
	}
	endTok, eErr := dec.Token()
	if eErr != nil || endTok != json.Delim('}') {
		return fail("unterminated lock verify response JSON")
	}
	if _, extra := dec.Token(); !errors.Is(extra, io.EOF) {
		return fail("unexpected trailing data after lock verify response JSON")
	}
	if !seen["ours"] || !seen["theirs"] {
		return fail("lock verify response requires both ours and theirs arrays")
	}
	return ours, theirs, nextCursor, nil
}

func writeWireLockJSON(buf *bytes.Buffer, lk lfs.Lock) {
	buf.WriteString(`{"id":`)
	ib, _ := json.Marshal(string(lk.ID))
	buf.Write(ib)
	buf.WriteString(`,"path":`)
	pb, _ := json.Marshal(lk.Path)
	buf.Write(pb)
	buf.WriteString(`,"locked_at":`)
	tb, _ := json.Marshal(lk.LockedAt.UTC().Format(time.RFC3339Nano))
	buf.Write(tb)
	buf.WriteString(`,"owner":{"name":`)
	ob, _ := json.Marshal(lk.OwnerName)
	buf.Write(ob)
	buf.WriteString(`}}`)
}

func decodeWireLockArray(dec *json.Decoder, endpoint string) ([]lfs.Lock, error) {
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('[') {
		return nil, &lfs.EndpointUnavailableError{
			Op:       "decode-lock-array",
			Endpoint: endpoint,
			Reason:   "locks field must be a JSON array (not null)",
		}
	}
	out := []lfs.Lock{}
	for dec.More() {
		lk, present, lErr := decodeWireLock(dec, endpoint)
		if lErr != nil {
			return nil, lErr
		}
		if !present {
			return nil, &lfs.EndpointUnavailableError{
				Op:       "decode-lock-array",
				Endpoint: endpoint,
				Reason:   "null lock element inside locks array",
			}
		}
		out = append(out, lk)
	}
	endTok, eErr := dec.Token()
	if eErr != nil || endTok != json.Delim(']') {
		return nil, &lfs.EndpointUnavailableError{
			Op:       "decode-lock-array",
			Endpoint: endpoint,
			Reason:   "unterminated locks JSON array",
		}
	}
	return out, nil
}

func decodeWireLock(dec *json.Decoder, endpoint string) (lfs.Lock, bool, error) {
	fail := func(reason string, cause error) (lfs.Lock, bool, error) {
		return lfs.Lock{}, false, &lfs.EndpointUnavailableError{
			Op:       "decode-lock",
			Endpoint: endpoint,
			Reason:   reason,
			Cause:    credential.RedactError(cause),
		}
	}
	tok, err := dec.Token()
	if err != nil {
		return fail("malformed lock JSON object", err)
	}
	if tok == nil {
		return lfs.Lock{}, false, nil
	}
	if tok != json.Delim('{') {
		return fail("lock must be a JSON object", nil)
	}

	var idStr, pathStr, lockedAtStr, ownerName string
	seen := make(map[string]bool, 4)
	for dec.More() {
		kTok, kErr := dec.Token()
		k, ok := kTok.(string)
		if kErr != nil || !ok {
			return fail("invalid key in lock JSON object", kErr)
		}
		switch k {
		case "id", "path", "locked_at", "owner":
			if seen[k] {
				return fail(fmt.Sprintf("duplicate %q member in lock JSON object", k), nil)
			}
			seen[k] = true
		}
		switch k {
		case "id":
			s, sErr := readJSONString(dec)
			if sErr != nil || s == "" {
				return fail("lock.id must be a non-empty string", sErr)
			}
			idStr = s
		case "path":
			s, sErr := readJSONString(dec)
			if sErr != nil || s == "" {
				return fail("lock.path must be a non-empty string", sErr)
			}
			pathStr = s
		case "locked_at":
			s, sErr := readJSONString(dec)
			if sErr != nil || s == "" {
				return fail("lock.locked_at must be an RFC 3339 string", sErr)
			}
			lockedAtStr = s
		case "owner":
			on, oErr := decodeOptionalOwner(dec)
			if oErr != nil {
				return fail(oErr.Error(), nil)
			}
			ownerName = on
		default:
			var ignored json.RawMessage
			if err := dec.Decode(&ignored); err != nil {
				return fail("malformed unknown member in lock JSON object", err)
			}
		}
	}
	endTok, eErr := dec.Token()
	if eErr != nil || endTok != json.Delim('}') {
		return fail("unterminated lock JSON object", eErr)
	}
	if !seen["id"] || !seen["path"] || !seen["locked_at"] {
		return fail("lock JSON object requires id, path, and locked_at", nil)
	}
	if vErr := lfs.ValidateLockPath(pathStr); vErr != nil {
		return fail("invalid lock.path in lock JSON object", vErr)
	}
	ts, pErr := time.Parse(time.RFC3339Nano, lockedAtStr)
	if pErr != nil {
		return fail("malformed RFC 3339 lock.locked_at timestamp", pErr)
	}
	return lfs.Lock{
		ID:        lfs.NewLockID(idStr),
		Path:      pathStr,
		LockedAt:  ts.UTC(),
		OwnerName: ownerName,
	}, true, nil
}

func decodeOptionalOwner(dec *json.Decoder) (string, error) {
	tok, err := dec.Token()
	if err != nil {
		return "", err
	}
	if tok == nil {
		return "", nil
	}
	if tok != json.Delim('{') {
		return "", errors.New("lock.owner must be null or a JSON object")
	}
	var name string
	seenName := false
	for dec.More() {
		kTok, kErr := dec.Token()
		k, ok := kTok.(string)
		if kErr != nil || !ok {
			return "", errors.New("invalid key in lock.owner")
		}
		if k == "name" {
			if seenName {
				return "", errors.New("duplicate name in lock.owner")
			}
			seenName = true
			s, sErr := readJSONString(dec)
			if sErr != nil {
				return "", errors.New("lock.owner.name must be a string")
			}
			name = s
		} else {
			var ignored json.RawMessage
			if err := dec.Decode(&ignored); err != nil {
				return "", errors.New("malformed unknown member in lock.owner")
			}
		}
	}
	endTok, eErr := dec.Token()
	if eErr != nil || endTok != json.Delim('}') {
		return "", errors.New("unterminated lock.owner object")
	}
	return name, nil
}

func readJSONString(dec *json.Decoder) (string, error) {
	tok, err := dec.Token()
	if err != nil {
		return "", err
	}
	s, ok := tok.(string)
	if !ok {
		return "", errors.New("expected string")
	}
	return s, nil
}

func readOptionalJSONString(dec *json.Decoder) (string, error) {
	tok, err := dec.Token()
	if err != nil {
		return "", err
	}
	if tok == nil {
		return "", nil
	}
	s, ok := tok.(string)
	if !ok {
		return "", errors.New("expected string or null")
	}
	return s, nil
}

func readJSONInt(dec *json.Decoder) (int, error) {
	tok, err := dec.Token()
	if err != nil {
		return 0, err
	}
	num, ok := tok.(json.Number)
	if !ok {
		return 0, errors.New("expected integer")
	}
	return strconv.Atoi(num.String())
}

func readOptionalRef(dec *json.Decoder) (string, error) {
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
	seen := false
	for dec.More() {
		kTok, kErr := dec.Token()
		k, ok := kTok.(string)
		if kErr != nil || !ok {
			return "", errors.New("invalid key in ref object")
		}
		if k == "name" {
			if seen {
				return "", errors.New("duplicate name in ref object")
			}
			seen = true
			s, sErr := readJSONString(dec)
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
	endTok, eErr := dec.Token()
	if eErr != nil || endTok != json.Delim('}') {
		return "", errors.New("unterminated ref object")
	}
	if !seen {
		return "", errors.New("ref object requires name")
	}
	return name, nil
}
