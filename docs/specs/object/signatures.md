# Object signatures

Splitting and placing signatures on commit and tag objects (including tags embedded in `mergetag` headers) is pure byte framing over open armored signature format definitions; cryptographic verification and signing are delegated to caller-supplied verifier and signer implementations. [Views](views.md) provide stored content streams; [builders](builders.md) provide unsigned commit and tag capabilities.

## Terminology

**signature format** (term): an open armored envelope definition pairing a non-empty format name without NUL, CR or LF with one or more armor-block opening/closing marker pairs (defaulting to built-in OpenPGP, X.509 and SSH formats, and extensible with custom armor definitions).

**signature split** (term): an unsigned result, or signed payload bytes, signature bytes and detected signature format, together with any unfolded `gpgsig` and `gpgsig-sha256` header signatures preserved in stored header order, derived from commit or tag content under a hash format.

**ambiguous signature** (term): the error kind caused by an unknown opening marker, incomplete or conflicting armor, an unsupported tag signature-header arrangement, or a signer output containing NUL or CR, lacking final LF, or containing multiple armor blocks.

**signature function failure** (term): the error kind wrapping a failure returned by the caller's signer or verifier implementation (distinct from an invalid-signature verification verdict).

**invalid signature format** (term): the error kind caused by a signature format or armor-block definition with an empty name/marker, embedded NUL/CR/LF bytes, or zero armor blocks.

**unsupported signature format** (term): the error kind reported by a format-multiplexing verifier when no verifier is registered for the detected signature format name.

## Markers and input validation

Default built-in opening and closing marker pairs are:
- OpenPGP (`openpgp`): `-----BEGIN PGP SIGNATURE-----` / `-----END PGP SIGNATURE-----` and `-----BEGIN PGP MESSAGE-----` / `-----END PGP MESSAGE-----`
- X.509 (`x509`): `-----BEGIN SIGNED MESSAGE-----` / `-----END SIGNED MESSAGE-----`
- SSH (`ssh`): `-----BEGIN SSH SIGNATURE-----` / `-----END SSH SIGNATURE-----`

Callers may supply explicit signature format sets to detection, splitting, verification and signing entry points; omitting explicit formats selects the built-in default formats.

**REQ-signature-format** (behavior): Format detection MUST use the opening marker at the start of signature bytes against the active signature format set (defaulting to OpenPGP, X.509 and SSH when no formats are supplied).

**REQ-signature-input** (behavior, refines REQ-object-view-header-odd): Commit or tag content that fails header-region framing, separator boundaries or required link-header grammar MUST fail splitting as malformed before signature interpretation.

## Commits

Commit splitting preserves all unfolded `gpgsig` and `gpgsig-sha256` headers in stored header order as header-signature records alongside the format-selected commit signature.

**REQ-signature-commit-header** (wire): The selected commit signature header MUST be `gpgsig` for SHA-1 and `gpgsig-sha256` for SHA-256, matched case-sensitively and followed by one space.

**REQ-signature-commit-value** (wire): Commit signature bytes MUST be the concatenation in stored order of every selected signature header's unfolded value (per `REQ-object-view-header-unfold`), with no added separators.

**REQ-signature-commit-payload** (wire): The signed payload bytes of a commit MUST be its content with every header-region line beginning with `gpgsig` and its space-led continuation lines removed, retaining all other bytes including the blank separator and message.

**REQ-signature-commit-unsigned** (behavior): A commit with no selected signature header for its hash format MUST split as unsigned, even if a signature header for the other hash format is present.

**REQ-signature-commit-repeat** (behavior): Repeated selected commit signature headers MUST be concatenated in stored order rather than refused solely for repetition.

## Tags

Tags carry signatures either as trailing armor in the tag message body or in `gpgsig` (SHA-1) and `gpgsig-sha256` (SHA-256) headers (for example on dual-signed or hash-translated tags). Trailing body armor takes precedence when a recognized opening-marker line is present in the tag message body; otherwise splitting selects the hash format's signature header if present, while always checking tag signature-header arrangement and preserving unfolded `gpgsig` and `gpgsig-sha256` headers in stored header order as header-signature records.

**REQ-signature-tag-boundary** (wire): When the tag body contains at least one LF-delimited line beginning with an opening marker of the active signature format set, trailing body armor MUST take precedence over signature headers with the candidate boundary at the start of the last such line.

**REQ-signature-tag-signature** (wire): Tag signature bytes MUST be every byte from the admitted body boundary to the end of content when a body opening-marker line is present, or else the unfolded value (per `REQ-object-view-header-unfold`) of the hash format's signature header (`gpgsig` for SHA-1 or `gpgsig-sha256` for SHA-256) validated against the active signature format set (failing with ambiguous signature when unframed or unrecognized), while preserving all unfolded `gpgsig` and `gpgsig-sha256` headers in stored order.

**REQ-signature-tag-payload** (wire): A signed tag's payload bytes MUST be every byte before the admitted body boundary when trailing body armor is selected, or the entire tag content including the blank separator and message body when a header signature is selected, minus the removed standard signature header blocks below.

**REQ-signature-tag-unsigned** (behavior): A tag with neither a line-initial opening marker of the active signature format set in its body nor a signature header for its hash format (`gpgsig` for SHA-1 or `gpgsig-sha256` for SHA-256) MUST split as unsigned with empty payload and signature (even if the other hash format's signature header is present), while preserving any unfolded `gpgsig` and `gpgsig-sha256` headers in stored order.

**REQ-signature-tag-header-removal** (wire): Tag payload construction for either trailing body armor or a selected signature header MUST remove headers named `gpgsig` or `gpgsig-sha256` (and their space-led continuations) before the empty header separator line, retaining any other `gpgsig`-prefixed headers.

**REQ-signature-tag-header-bound** (behavior): A tag that has duplicate `gpgsig` or `gpgsig-sha256` headers, more than two standard signature header blocks, or two standard signature header blocks not separated by a non-signature header MUST fail splitting with ambiguous signature regardless of whether trailing body armor is present.

**REQ-signature-tag-prefix-interleave** (behavior): A tag that has a nonstandard `gpgsig`-prefixed header immediately following a standard signature header (`gpgsig` or `gpgsig-sha256`) before the next ordinary header or separator MUST fail splitting with ambiguous signature regardless of whether trailing body armor is present.

**REQ-signature-tag-multiple-blocks** (behavior): When a tag body contains multiple complete armor blocks, splitting MUST select the last opening marker as the signature boundary and leave earlier complete blocks in the signed payload.

## Ambiguity

**REQ-signature-unknown** (behavior): Selected commit signature bytes that do not begin with a recognized opening marker of the active signature format set MUST fail splitting with ambiguous signature.

**REQ-signature-armor** (behavior): A selected signature lacking a matching closing-marker line, or containing another opening marker before its matching closing line, MUST fail splitting with ambiguous signature.

**REQ-signature-mixed-formats** (behavior): Concatenated selected commit signatures whose opening markers identify different signature formats MUST fail splitting with ambiguous signature.

**REQ-signature-tag-incomplete-prefix** (behavior): A tag containing an opening-marker line before the selected boundary without a matching closing line before the next opening marker MUST fail splitting with ambiguous signature.

## Verification, signing, and mergetags

**REQ-signature-verifier** (structural): Verification over a commit, tag or pre-computed split MUST accept a caller-supplied verifier (including function adapters or a format-multiplexing verifier) taking a cancellation signal, signed payload bytes, signature bytes and detected signature format and returning validity and signer metadata or an error.

**REQ-signature-verify-input** (behavior): Verification of a signed split MUST pass its exact signed payload bytes, signature bytes and detected format to the supplied verifier unmodified.

**REQ-signature-verdict** (behavior): Verification MUST return the caller verifier's validity and signer output without imposing library trust policy.

**REQ-signature-unsigned-verification** (behavior): Verification of an unsigned object or split MUST report unsigned without invoking the verifier.

**REQ-signature-signer** (structural): Signing an unsigned commit or tag capability MUST accept a caller-supplied signer (including function adapters) taking a cancellation signal and the unsigned bytes and returning signature bytes or an error, validating against the active signature format set and yielding a new signed commit or tag capability that preserves the input's bound domain relationships.

**REQ-signature-signal** (structural): Signing and verification MUST pass their cancellation signal to the supplied signer or verifier.

**REQ-signature-cancel** (behavior): Signing or verification invoked with a cancelled signal (after higher-precedence input errors under `REQ-signature-error-order`) or cancelled while the callback runs MUST fail with the cancelled error and return no signed object or verdict.

**REQ-signature-sign-input** (behavior): Signing an unsigned commit or tag MUST pass its exact unsigned content bytes to the signer.

**REQ-signature-commit-placement** (wire): Commit signing MUST insert the signature as the hash format's selected header (`gpgsig` or `gpgsig-sha256`) after all unsigned headers and before the empty separator line, prefixing line one with `<header> ` and continuation lines with ` `.

**REQ-signature-tag-placement** (wire): Tag signing MUST append the signature bytes directly to the unsigned tag bytes.

**REQ-signature-sign-framing** (behavior): A signer result containing NUL or CR, lacking a final LF, containing more than one opening-marker line, or failing armor validation against the active signature format set MUST fail placement with ambiguous signature.

**REQ-signature-sign-tag-boundary** (behavior): Tag signing on unsigned content that does not end with LF MUST fail as invalid object (`signatureBoundary`) before invoking the signer.

**REQ-signature-sign-existing** (behavior): Signing a commit or tag that already has a `gpgsig`-prefixed header, or a tag whose message contains a line-initial opening marker of the active signature format set, MUST fail as invalid object (`existingSignature`) before invoking the signer.

**REQ-signature-placement-roundtrip** (invariant): Splitting a newly signed commit or tag under its hash format and active signature format set MUST recover the exact unsigned bytes passed to the signer and the exact signature bytes returned by the signer.

**REQ-signature-caller-function** (behavior): Caller-supplied signer and verifier implementations MUST be invoked directly in-process without implicit subprocess execution or ambient environment reads.

**REQ-signature-cryptography-seam** (structural): Object-signature operations MUST delegate all cryptographic signing and verification to caller-supplied signer and verifier implementations.

**REQ-signature-mergetag** (behavior): Splitting a commit's `mergetag` header MUST apply the tag split rules under the commit's hash format and active signature format set to that header's unfolded value (`REQ-object-view-header-unfold`).

**REQ-signature-mergetag-independent** (invariant): Splitting or verifying a commit's own signature MUST NOT implicitly verify embedded `mergetag` headers.

## Errors and precedence

**REQ-signature-function-failure** (behavior): A non-cancellation error returned by a signer or registered verifier callback MUST be wrapped as signature function failure rather than converted into an invalid-signature verdict (while format-multiplexing dispatch for an unregistered format name fails directly with unsupported signature format).

**REQ-signature-error-data** (behavior): An ambiguous signature error MUST carry the reason and offending byte offsets in the object content or signer output.

**REQ-signature-error-kinds** (behavior): Ambiguous signature, signature function failure, invalid signature format and unsupported signature format MUST be distinguishable from each other and from malformed and invalid object errors.

**REQ-signature-error-order** (behavior): Format-definition, input and split validation errors MUST precede callback invocation, with malformed taking precedence over ambiguous signature.

## OpenSSH SSHSIG envelope and certificate codec

`object/signature/sshsig` provides an in-process OpenSSH `SSHSIG` version 1 binary and PEM-armored wire codec (`-----BEGIN SSH SIGNATURE-----` / `-----END SSH SIGNATURE-----`) and signer/verifier adapters over standard cryptographic signers and public keys, without invoking external `ssh-keygen` subprocesses.

**REQ-sshsig-wire-envelope** (wire): Binary `SSHSIG` encoding and decoding MUST implement OpenSSH `PROTOCOL.sshsig` version 1: 6-byte `"SSHSIG"` magic, big-endian 32-bit unsigned integer version `1`, length-prefixed SSH wire public-key or user-certificate blob, non-empty namespace string (`"git"` by default for Git objects), reserved string, hash algorithm (`"sha512"` by default, admitting `"sha256"` and `"sha512"` on decode), and length-prefixed SSH signature blob, rejecting trailing bytes, unsupported versions, empty namespaces, or unknown hash algorithms as malformed `SSHSIG` envelopes.

**REQ-sshsig-preimage** (wire): Signing and verification MUST compute and verify the signature over the exact OpenSSH `SSHSIG` preimage `"SSHSIG" || string(namespace) || string(reserved) || string(hash_algorithm) || string(H(payload))`, where `H(payload)` is the raw SHA-256 or SHA-512 digest selected by `hash_algorithm`, rejecting any valid cryptographic signature whose envelope `namespace` differs from the caller's required namespace.

**REQ-sshsig-armor** (wire): Armored `SSHSIG` framing MUST emit canonical 70-column Base64 lines between `-----BEGIN SSH SIGNATURE-----\n` and `-----END SSH SIGNATURE-----\n` on encode and, on decode, strip strict `SSHSIG` PEM armor, accept LF-separated non-empty Base64 lines of arbitrary valid column widths, Base64-decode the body, and reject embedded NUL/CR bytes, non-Base64 characters outside LF line breaks, or extra armor blocks before cryptographic verification.

**REQ-sshsig-key-algorithms** (behavior): Raw public-key and signature wire handling MUST support `ssh-ed25519`, `ecdsa-sha2-nistp256`, `ecdsa-sha2-nistp384`, `ecdsa-sha2-nistp521`, and RSA (`ssh-rsa` public-key wire encoding paired with `rsa-sha2-256` or `rsa-sha2-512` signature algorithms, rejecting legacy SHA-1 `ssh-rsa` signatures), verifying that the inner signature blob's algorithm is compatible with the envelope's public-key or certificate subject key.

**REQ-sshsig-certificates** (wire): Envelope public-key decoding and signing MUST accept OpenSSH v01 user certificates (`ssh-ed25519-cert-v01@openssh.com`, `ecdsa-sha2-nistp256-cert-v01@openssh.com`, `ecdsa-sha2-nistp384-cert-v01@openssh.com`, `ecdsa-sha2-nistp521-cert-v01@openssh.com`, and `ssh-rsa-cert-v01@openssh.com`), parsing `nonce`, subject public key, `serial`, certificate type (requiring user certificate type `1`), `key_id`, `valid_principals`, `valid_after`, `valid_before`, `critical_options`, `extensions`, `reserved`, `signature_key` (requiring a supported raw CA public key and rejecting nested certificates), and the CA `signature`.

**REQ-sshsig-certificate-verification** (behavior): When an `SSHSIG` envelope carries an OpenSSH user certificate, verification MUST cryptographically verify both the subject key's signature over the `SSHSIG` preimage and the `signature_key` CA signature over the signed certificate prefix (rejecting nested-certificate CA keys, SHA-1 `ssh-rsa` CA signatures, and host certificates) and expose the parsed certificate metadata (`serial`, `key_id`, `principals`, `valid_after`, `valid_before`, `critical_options`, `extensions`, and `signature_key` CA public key) to the caller's trust evaluator without hardcoding principal lists, `allowed_signers` file parsing, or wall-clock policy inside the codec.

**REQ-sshsig-adapters** (structural, refines REQ-signature-signer): The SSHSIG codec MUST provide object-signature signer and verifier implementations backed directly by a caller-supplied cryptographic signer (with either a raw public key or an OpenSSH user certificate) and caller-supplied key/certificate trust callbacks, returning an invalid-signature verdict without error for malformed `SSHSIG` armor or wire bytes, disallowed algorithms or certificate types, `namespace` mismatches, cryptographic or CA signature failures, and trust-callback rejections, while propagating caller cancellation and wrapping cryptographic signer errors or operational trust-callback errors as signature function failures.
