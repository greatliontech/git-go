package sshsig

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"errors"
	"github.com/greatliontech/git-go/lib/opt"
	"io"
	"sync"

	"github.com/greatliontech/git-go/object"
)

type keyFixtureSet struct {
	edPriv     ed25519.PrivateKey
	edPub      PublicKey
	p256Priv   *ecdsa.PrivateKey
	p256Pub    PublicKey
	p384Priv   *ecdsa.PrivateKey
	p384Pub    PublicKey
	p521Priv   *ecdsa.PrivateKey
	p521Pub    PublicKey
	rsaPriv    *rsa.PrivateKey
	rsaPub     PublicKey
	altEdPriv  ed25519.PrivateKey
	altEdPub   PublicKey
	altRSAPriv *rsa.PrivateKey
	altRSAPub  PublicKey
}

var (
	sharedFixturesOnce sync.Once
	sharedFixtures     keyFixtureSet
)

func getKeyFixtures() keyFixtureSet {
	sharedFixturesOnce.Do(func() {
		edPubRaw, edPriv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			panic(err)
		}
		edPub, err := PublicKeyFromCrypto(edPubRaw)
		if err != nil {
			panic(err)
		}

		altEdPubRaw, altEdPriv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			panic(err)
		}
		altEdPub, err := PublicKeyFromCrypto(altEdPubRaw)
		if err != nil {
			panic(err)
		}

		p256Priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			panic(err)
		}
		p256Pub, err := PublicKeyFromCrypto(&p256Priv.PublicKey)
		if err != nil {
			panic(err)
		}

		p384Priv, err := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
		if err != nil {
			panic(err)
		}
		p384Pub, err := PublicKeyFromCrypto(&p384Priv.PublicKey)
		if err != nil {
			panic(err)
		}

		p521Priv, err := ecdsa.GenerateKey(elliptic.P521(), rand.Reader)
		if err != nil {
			panic(err)
		}
		p521Pub, err := PublicKeyFromCrypto(&p521Priv.PublicKey)
		if err != nil {
			panic(err)
		}

		rsaPriv, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			panic(err)
		}
		rsaPub, err := PublicKeyFromCrypto(&rsaPriv.PublicKey)
		if err != nil {
			panic(err)
		}

		altRSAPriv, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			panic(err)
		}
		altRSAPub, err := PublicKeyFromCrypto(&altRSAPriv.PublicKey)
		if err != nil {
			panic(err)
		}

		sharedFixtures = keyFixtureSet{
			edPriv:     edPriv,
			edPub:      edPub,
			p256Priv:   p256Priv,
			p256Pub:    p256Pub,
			p384Priv:   p384Priv,
			p384Pub:    p384Pub,
			p521Priv:   p521Priv,
			p521Pub:    p521Pub,
			rsaPriv:    rsaPriv,
			rsaPub:     rsaPub,
			altEdPriv:  altEdPriv,
			altEdPub:   altEdPub,
			altRSAPriv: altRSAPriv,
			altRSAPub:  altRSAPub,
		}
	})
	return sharedFixtures
}

type namedSignerFixture struct {
	name      string
	signer    crypto.Signer
	pub       PublicKey
	rsaSigAlg SignatureAlgorithm
}

func allSignerFixtures() []namedSignerFixture {
	fx := getKeyFixtures()
	return []namedSignerFixture{
		{name: "ed25519", signer: fx.edPriv, pub: fx.edPub, rsaSigAlg: SigRSASHA512},
		{name: "ecdsa_p256", signer: fx.p256Priv, pub: fx.p256Pub, rsaSigAlg: SigRSASHA512},
		{name: "ecdsa_p384", signer: fx.p384Priv, pub: fx.p384Pub, rsaSigAlg: SigRSASHA512},
		{name: "ecdsa_p521", signer: fx.p521Priv, pub: fx.p521Pub, rsaSigAlg: SigRSASHA512},
		{name: "rsa_sha256", signer: fx.rsaPriv, pub: fx.rsaPub, rsaSigAlg: SigRSASHA256},
		{name: "rsa_sha512", signer: fx.rsaPriv, pub: fx.rsaPub, rsaSigAlg: SigRSASHA512},
	}
}

type failingCryptoSigner struct {
	pub       crypto.PublicKey
	signErr   error
	cancelFn  context.CancelFunc
	badSigLen []byte
}

func (f *failingCryptoSigner) Public() crypto.PublicKey {
	return f.pub
}

func (f *failingCryptoSigner) Sign(_ io.Reader, _ []byte, _ crypto.SignerOpts) ([]byte, error) {
	if f.cancelFn != nil {
		f.cancelFn()
	}
	if f.signErr != nil {
		return nil, f.signErr
	}
	if f.badSigLen != nil {
		return f.badSigLen, nil
	}
	return nil, errors.New("signer failure")
}

func buildUnsignedTestCommitAndTag(ctx context.Context, format object.Format) (object.Commit, object.Tag, error) {
	ident := object.Identity{
		Name:  "Alice Signer",
		Email: "alice@example.com",
		When:  object.RecordedTime{Seconds: 1700000000},
	}
	blob, err := object.NewBlob(ctx, format, object.NewStringContent("signed file contents\n"))
	if err != nil {
		return nil, nil, err
	}
	entry, err := object.NewEntry("README.md", object.ModeRegular, blob)
	if err != nil {
		return nil, nil, err
	}
	tree, err := object.NewTree(ctx, format, []object.Entry{entry})
	if err != nil {
		return nil, nil, err
	}
	commit, err := object.NewCommit(ctx, format, object.CommitSpec{
		Tree:      tree,
		Author:    ident,
		Committer: ident,
		Message:   object.NewStringContent("Signed commit message\n"),
	})
	if err != nil {
		return nil, nil, err
	}
	tag, err := object.NewTag(ctx, format, object.TagSpec{
		Target:  commit,
		Name:    "v1.0.0",
		Tagger:  opt.Of(ident),
		Message: object.NewStringContent("Annotated release tag\n"),
	})
	if err != nil {
		return nil, nil, err
	}
	return commit, tag, nil
}
