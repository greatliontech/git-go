package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/greatliontech/git-go/index"
	"github.com/greatliontech/git-go/index/dirc"
	"github.com/greatliontech/git-go/object"
)

// sigDeployMeta is a custom 4-byte uppercase ('A'..'Z') optional DIRC extension
// signature. An uppercase first byte marks the extension as optional so standard
// Git readers safely skip it, while extension-aware callers decode it into a
// typed DeployManifest.
var sigDeployMeta = [4]byte{'D', 'P', 'L', 'Y'}

// DeployManifest is encoded as JSON inside the custom 'DPLY' DIRC extension.
type DeployManifest struct {
	SchemaVersion int               `json:"schema_version"`
	Environment   string            `json:"environment"`
	TicketID      string            `json:"ticket_id"`
	Owners        map[string]string `json:"owners"`
}

// DeployExtension implements dirc.Extension for typed decoding via dirc.DecodeDetailed.
type DeployExtension struct {
	Manifest DeployManifest
}

func (e DeployExtension) Signature() dirc.ExtensionSignature {
	return dirc.ExtensionSignatureFromBytes(sigDeployMeta)
}

func (e DeployExtension) EncodeExtension(_ object.Format) ([]byte, error) {
	return encodeManifest(e.Manifest)
}

func encodeManifest(m DeployManifest) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(m); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func decodeDeployExtension(sig dirc.ExtensionSignature, data []byte, _ object.Format) (dirc.Extension, error) {
	if sig != dirc.ExtensionSignatureFromBytes(sigDeployMeta) {
		return nil, fmt.Errorf("unexpected extension signature %q", sig.String())
	}
	var m DeployManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	return DeployExtension{Manifest: m}, nil
}

type dircRoundTripResult struct {
	wireBytes    int
	entryCount   int
	isOptional   bool
	plainIgnored bool
	ticketID     string
}

// roundTripDeployIndex encodes a SHA-256 DIRC v4 index carrying the custom
// 'DPLY' extension and decodes it twice: first with a plain reader (which skips
// unknown optional extensions) and then with a registered typed decoder.
func roundTripDeployIndex(blob1, blob2 object.Blob) (dircRoundTripResult, error) {
	idx := index.New(object.SHA256)
	if err := idx.Set(index.Entry{
		Path:  "deploy/service.yaml",
		Mode:  object.ModeRegular,
		ID:    blob2.ID(),
		Stage: index.StageMerged,
		Stat:  index.Stat{Size: uint32(len("image: app:v1.1.0\n"))},
	}); err != nil {
		return dircRoundTripResult{}, err
	}
	if err := idx.Set(index.Entry{
		Path:  "deploy/previous.yaml",
		Mode:  object.ModeRegular,
		ID:    blob1.ID(),
		Stage: index.StageMerged,
		Stat:  index.Stat{Size: uint32(len("image: app:v1.0.0\n"))},
	}); err != nil {
		return dircRoundTripResult{}, err
	}

	manifest := DeployManifest{
		SchemaVersion: 1,
		Environment:   "prod",
		TicketID:      "CHG-4821",
		Owners: map[string]string{
			"deploy/service.yaml":  "team-edge",
			"deploy/previous.yaml": "team-edge",
		},
	}
	extPayload, err := encodeManifest(manifest)
	if err != nil {
		return dircRoundTripResult{}, err
	}
	if err := idx.SetExtension(sigDeployMeta, extPayload); err != nil {
		return dircRoundTripResult{}, err
	}

	encOpts := dirc.DefaultEncodeOptions()
	encOpts.Version = 4
	dircBytes, err := dirc.Encode(idx, encOpts)
	if err != nil {
		return dircRoundTripResult{}, err
	}

	// Standard reader safely ignores unknown optional uppercase ('DPLY') extensions.
	plainDecOpts := dirc.DefaultDecodeOptions()
	plainDecOpts.Format = object.SHA256
	plainDecoded, err := dirc.Decode(dircBytes, plainDecOpts)
	if err != nil {
		return dircRoundTripResult{}, err
	}
	_, plainHasExt := plainDecoded.Extension(sigDeployMeta)

	// Registering a custom ExtensionDecoder preserves the raw bytes on Index and
	// returns a typed DeployExtension alongside it in DecodeDetailed.
	extSig := dirc.ExtensionSignatureFromBytes(sigDeployMeta)
	awareDecOpts := dirc.DefaultDecodeOptions()
	awareDecOpts.Format = object.SHA256
	awareDecOpts.ExtensionDecoders = map[dirc.ExtensionSignature]dirc.ExtensionDecoder{
		extSig: dirc.ExtensionDecoderFunc(decodeDeployExtension),
	}
	detailed, err := dirc.DecodeDetailed(dircBytes, awareDecOpts)
	if err != nil {
		return dircRoundTripResult{}, err
	}
	roundTripPayload, hasRoundTrip := detailed.Index.Extension(sigDeployMeta)
	if !hasRoundTrip || !bytes.Equal(roundTripPayload, extPayload) {
		return dircRoundTripResult{}, errors.New("custom DPLY extension payload failed DIRC round-trip")
	}
	typedExt := detailed.Extensions[0].(DeployExtension)

	return dircRoundTripResult{
		wireBytes:    len(dircBytes),
		entryCount:   detailed.Index.EntryCount(),
		isOptional:   extSig.IsOptional(),
		plainIgnored: !plainHasExt,
		ticketID:     typedExt.Manifest.TicketID,
	}, nil
}
