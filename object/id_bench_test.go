package object

import "testing"

var (
	benchIDParsedSink  ID
	benchIDStringSink  string
	benchIDCompareSink int
)

//gofresh:pure
func BenchmarkIDValues(b *testing.B) {
	const sha1Hex = "e69de29bb2d1d6434b8b29ae775ad8c2e48c5391"
	const sha1PeerHex = "e69de29bb2d1d6434b8b29ae775ad8c2e48c5390"
	const sha256Hex = "473a0f4c3be8a93681a267e3b1e9a7dcda1185436fe141f7749120a303721813"
	const sha256PeerHex = "473a0f4c3be8a93681a267e3b1e9a7dcda1185436fe141f7749120a303721812"

	sha1ID, err := ParseID(SHA1, sha1Hex)
	if err != nil {
		b.Fatal(err)
	}
	sha1PeerID, err := ParseID(SHA1, sha1PeerHex)
	if err != nil {
		b.Fatal(err)
	}
	sha256ID, err := ParseID(SHA256, sha256Hex)
	if err != nil {
		b.Fatal(err)
	}
	sha256PeerID, err := ParseID(SHA256, sha256PeerHex)
	if err != nil {
		b.Fatal(err)
	}
	sha1Raw := sha1ID.RawBytes()
	sha256Raw := sha256ID.RawBytes()

	b.Run("ParseID/sha1", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(SHA1HexSize)
		for b.Loop() {
			id, err := ParseID(SHA1, sha1Hex)
			if err != nil || !id.IsSet() {
				b.Fatal(err)
			}
			benchIDParsedSink = id
		}
	})

	b.Run("ParseID/sha256", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(SHA256HexSize)
		for b.Loop() {
			id, err := ParseID(SHA256, sha256Hex)
			if err != nil || !id.IsSet() {
				b.Fatal(err)
			}
			benchIDParsedSink = id
		}
	})

	b.Run("IDFromRawBytes/sha1", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(SHA1RawSize)
		for b.Loop() {
			id, err := IDFromRawBytes(SHA1, sha1Raw)
			if err != nil || !id.IsSet() {
				b.Fatal(err)
			}
			benchIDParsedSink = id
		}
	})

	b.Run("IDFromRawBytes/sha256", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(SHA256RawSize)
		for b.Loop() {
			id, err := IDFromRawBytes(SHA256, sha256Raw)
			if err != nil || !id.IsSet() {
				b.Fatal(err)
			}
			benchIDParsedSink = id
		}
	})

	b.Run("String/sha1", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(SHA1HexSize)
		for b.Loop() {
			s := sha1ID.String()
			if len(s) != SHA1HexSize {
				b.Fatal("unexpected hex len")
			}
			benchIDStringSink = s
		}
	})

	b.Run("String/sha256", func(b *testing.B) {
		b.ReportAllocs()
		b.SetBytes(SHA256HexSize)
		for b.Loop() {
			s := sha256ID.String()
			if len(s) != SHA256HexSize {
				b.Fatal("unexpected hex len")
			}
			benchIDStringSink = s
		}
	})

	b.Run("Compare/sha1", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			cmpRes := sha1ID.Compare(sha1PeerID)
			if cmpRes <= 0 {
				b.Fatal("unexpected compare result")
			}
			benchIDCompareSink = cmpRes
		}
	})

	b.Run("Compare/sha256", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			cmpRes := sha256ID.Compare(sha256PeerID)
			if cmpRes <= 0 {
				b.Fatal("unexpected compare result")
			}
			benchIDCompareSink = cmpRes
		}
	})
}
