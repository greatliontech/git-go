# SHA-1 collision vectors

`sha-mbles-1.b64` and `sha-mbles-2.b64` are base64 representations of the
640-byte chosen-prefix collision examples distributed in
`github.com/pjbgf/sha1cd` v0.6.0, `test/testdata/files/sha-mbles-{1,2}.bin`.
The storage encoding is changed; the decoded input bytes are unchanged.
The examples originate from the SHA-1 is a Shambles work by Gaëtan Leurent
and Thomas Peyrin: <https://sha-mbles.github.io/>.

Decoded SHA-256 checksums:

- `sha-mbles-1`: `3ead211681cec93d265c8ac123dd062e105408cebf82fa6e2b126f4f40bcb88c`
- `sha-mbles-2`: `208feafe1c6a95c73f662514ac48761f25e1f3b74922521a98d9ce287f4a2197`

The distribution's license is retained in `LICENSE.sha1cd`. These are fixed
cryptographic challenge inputs, not frozen Git-generated object fixtures.
Tests distinguish raw detector inputs from the same bytes under Git object
framing; prefixing the data changes the hash state at the collision blocks.
