package secrets

import (
	"bytes"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math/big"
	"regexp"
	"strings"
	"time"
)

// Bounds of the keys a person can import. RSA keys under 2048 bits are not safe and over 4096 bits
// make every verification slow for every service; HS256 keys under 32 bytes are below PostgREST's
// floor for a secret.
const (
	minRSABits    = 2048
	maxRSABits    = 4096
	minHS256Bytes = 32
)

// kidRE is the shape the Management API's SigningKeyResponse.id accepts: a uuid with a version digit
// 1 to 8 and an RFC 4122 variant.
var kidRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// ValidKeyID reports whether s is a uuid that can be a signing key id.
func ValidKeyID(s string) bool { return kidRE.MatchString(s) }

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// jwk is a JWK as an ordered set of members; encoding/json sorts the map keys, which keeps the
// rendering stable (the fingerprint and the env files depend on it).
type jwk map[string]any

func (j jwk) json() json.RawMessage {
	b, err := json.Marshal(j)
	if err != nil {
		panic(err) // a map of strings, bools and string slices
	}
	return b
}

// jwkHeader is what every JWK of a signing key carries besides its key material.
func jwkHeader(kty, alg, kid string, ops []string) jwk {
	return jwk{"kty": kty, "alg": alg, "kid": kid, "use": "sig", "key_ops": ops, "ext": true}
}

var (
	opsSignVerify = []string{"sign", "verify"}
	opsVerify     = []string{"verify"}
)

func fixed(n *big.Int, size int) []byte { return n.FillBytes(make([]byte, size)) }

// ecJWK renders an ES256 key; priv nil renders the public half.
func ecJWK(kid string, pub *ecdsa.PublicKey, d *big.Int, ops []string) jwk {
	raw, err := pub.Bytes() // 0x04 || X || Y
	if err != nil {
		panic(err)
	}
	j := jwkHeader("EC", AlgES256, kid, ops)
	j["crv"], j["x"], j["y"] = "P-256", b64(raw[1:33]), b64(raw[33:65])
	if d != nil {
		j["d"] = b64(fixed(d, 32))
	}
	return j
}

// rsaJWK renders an RS256 key; priv nil renders the public half.
func rsaJWK(kid string, pub *rsa.PublicKey, priv *rsa.PrivateKey, ops []string) jwk {
	j := jwkHeader("RSA", AlgRS256, kid, ops)
	j["n"], j["e"] = b64(pub.N.Bytes()), b64(big.NewInt(int64(pub.E)).Bytes())
	if priv != nil {
		p, q := priv.Primes[0], priv.Primes[1]
		one := big.NewInt(1)
		dp := new(big.Int).Mod(priv.D, new(big.Int).Sub(p, one))
		dq := new(big.Int).Mod(priv.D, new(big.Int).Sub(q, one))
		qi := new(big.Int).ModInverse(q, p)
		j["d"], j["p"], j["q"] = b64(priv.D.Bytes()), b64(p.Bytes()), b64(q.Bytes())
		j["dp"], j["dq"], j["qi"] = b64(dp.Bytes()), b64(dq.Bytes()), b64(qi.Bytes())
	}
	return j
}

func octJWK(kid string, key []byte, ops []string) jwk {
	j := jwkHeader("oct", AlgHS256, kid, ops)
	j["k"] = b64(key)
	return j
}

// GenerateSigningKey makes a key of algorithm alg for project ref. The caller sets the status.
func GenerateSigningKey(ref, alg string, now time.Time) (SigningKeyRecord, error) {
	r := SigningKeyRecord{ID: NewUUID(), Algorithm: alg, Ref: ref, CreatedAt: now, UpdatedAt: now}
	switch alg {
	case AlgES256:
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return r, err
		}
		r.PrivateJWK = ecJWK(r.ID, &k.PublicKey, k.D, opsSignVerify).json()
		r.PublicJWK = ecJWK(r.ID, &k.PublicKey, nil, opsVerify).json()
	case AlgRS256:
		k, err := rsa.GenerateKey(rand.Reader, 2048)
		if err != nil {
			return r, err
		}
		r.PrivateJWK = rsaJWK(r.ID, &k.PublicKey, k, opsSignVerify).json()
		r.PublicJWK = rsaJWK(r.ID, &k.PublicKey, nil, opsVerify).json()
	case AlgHS256:
		r.PrivateJWK = octJWK(r.ID, RandomBytes(32), opsSignVerify).json()
	case AlgEdDSA:
		return r, ErrEdDSANotAvailable
	default:
		return r, invalidf("%q is not a signing key algorithm; use ES256, RS256 or HS256.", alg)
	}
	return r, nil
}

// jwkInput is the member set the importer reads. Unknown members are ignored: they are not stored.
type jwkInput struct {
	Kty    string   `json:"kty"`
	Alg    string   `json:"alg"`
	Kid    string   `json:"kid"`
	Use    string   `json:"use"`
	KeyOps []string `json:"key_ops"`
	Ext    *bool    `json:"ext"`
	Crv    string   `json:"crv"`
	X      string   `json:"x"`
	Y      string   `json:"y"`
	D      string   `json:"d"`
	N      string   `json:"n"`
	E      string   `json:"e"`
	P      string   `json:"p"`
	Q      string   `json:"q"`
	K      string   `json:"k"`
}

func decodeB64(name, s string) ([]byte, error) {
	s = strings.TrimRight(s, "=")
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, invalidf("The %q member of the key is not base64url.", name)
	}
	return b, nil
}

// checkJWKMeta validates the members every JWK shares and returns the algorithm the key is for.
func checkJWKMeta(alg string, in jwkInput) error {
	if in.Alg != "" && in.Alg != alg {
		return invalidf("The key's alg %q does not match the algorithm %q.", in.Alg, alg)
	}
	if in.Use != "" && in.Use != "sig" {
		return invalidf("The key's use must be \"sig\".")
	}
	if in.Ext != nil && !*in.Ext {
		return invalidf("The key's ext must be true.")
	}
	if in.KeyOps != nil {
		ops := append([]string(nil), in.KeyOps...)
		if len(ops) != 2 || !((ops[0] == "sign" && ops[1] == "verify") || (ops[0] == "verify" && ops[1] == "sign")) {
			return invalidf("The key's key_ops must be [\"sign\", \"verify\"].")
		}
	}
	return nil
}

// ImportSigningKey validates a private JWK a person supplies (the Management API's private_jwk, or the
// output of `supabase gen signing-key`) and returns a record for it: algorithm alg, the key's own
// kid when it has a valid unused one, otherwise a new id. The JWK that is stored is rebuilt from the
// parsed key, never the input.
func ImportSigningKey(ref, alg string, raw json.RawMessage, existing *SigningSet, now time.Time) (SigningKeyRecord, error) {
	r := SigningKeyRecord{Algorithm: alg, Ref: ref, CreatedAt: now, UpdatedAt: now}
	if alg == AlgEdDSA {
		return r, ErrEdDSANotAvailable
	}
	var in jwkInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return r, invalidf("The private_jwk is not a JSON object.")
	}
	wantKty, ok := map[string]string{AlgES256: "EC", AlgRS256: "RSA", AlgHS256: "oct"}[alg]
	if !ok {
		return r, invalidf("%q is not a signing key algorithm; use ES256, RS256 or HS256.", alg)
	}
	if in.Kty != wantKty {
		return r, invalidf("An %s key must be an %s key (kty %q).", alg, wantKty, wantKty)
	}
	if err := checkJWKMeta(alg, in); err != nil {
		return r, err
	}
	r.ID = NewUUID()
	if in.Kid != "" {
		kid := strings.ToLower(in.Kid)
		if !ValidKeyID(kid) {
			return r, invalidf("The key's kid must be a uuid.")
		}
		if _, dup := existing.Record(kid); dup {
			return r, conflictf("A signing key with that kid exists.")
		}
		r.ID = kid
	}
	switch alg {
	case AlgES256:
		if in.Kty != "EC" || in.Crv != "P-256" {
			return r, invalidf("An ES256 key must be an EC key on the curve P-256.")
		}
		d, err := decodeB64("d", in.D)
		if err != nil || len(d) == 0 {
			return r, invalidf("The key has no private member d; a signing key must be private.")
		}
		x, err := decodeB64("x", in.X)
		if err != nil {
			return r, err
		}
		y, err := decodeB64("y", in.Y)
		if err != nil {
			return r, err
		}
		if len(d) != 32 || len(x) != 32 || len(y) != 32 {
			return r, invalidf("The EC key's x, y and d must be 32 bytes.")
		}
		priv, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), d)
		if err != nil {
			return r, invalidf("The EC private key d is not valid on P-256.")
		}
		raw, _ := priv.PublicKey.Bytes()
		if !bytes.Equal(raw[1:33], x) || !bytes.Equal(raw[33:65], y) {
			return r, invalidf("The EC key's public point does not belong to its private key d.")
		}
		r.PrivateJWK = ecJWK(r.ID, &priv.PublicKey, priv.D, opsSignVerify).json()
		r.PublicJWK = ecJWK(r.ID, &priv.PublicKey, nil, opsVerify).json()
	case AlgRS256:
		if in.Kty != "RSA" {
			return r, invalidf("An RS256 key must be an RSA key.")
		}
		priv, err := rsaFromInput(in)
		if err != nil {
			return r, err
		}
		r.PrivateJWK = rsaJWK(r.ID, &priv.PublicKey, priv, opsSignVerify).json()
		r.PublicJWK = rsaJWK(r.ID, &priv.PublicKey, nil, opsVerify).json()
	case AlgHS256:
		if in.Kty != "oct" {
			return r, invalidf("An HS256 key must be an oct key.")
		}
		k, err := decodeB64("k", in.K)
		if err != nil {
			return r, err
		}
		if len(k) < minHS256Bytes {
			return r, invalidf("An HS256 key must be at least %d bytes long.", minHS256Bytes)
		}
		r.PrivateJWK = octJWK(r.ID, k, opsSignVerify).json()
	default:
		return r, invalidf("%q is not a signing key algorithm; use ES256, RS256 or HS256.", alg)
	}
	return r, nil
}

func rsaFromInput(in jwkInput) (*rsa.PrivateKey, error) {
	get := func(name, v string) (*big.Int, error) {
		b, err := decodeB64(name, v)
		if err != nil {
			return nil, err
		}
		if len(b) == 0 {
			return nil, invalidf("The RSA key has no member %q; a signing key must be private.", name)
		}
		return new(big.Int).SetBytes(b), nil
	}
	n, err := get("n", in.N)
	if err != nil {
		return nil, err
	}
	e, err := get("e", in.E)
	if err != nil {
		return nil, err
	}
	d, err := get("d", in.D)
	if err != nil {
		return nil, err
	}
	p, err := get("p", in.P)
	if err != nil {
		return nil, err
	}
	q, err := get("q", in.Q)
	if err != nil {
		return nil, err
	}
	if n.BitLen() < minRSABits {
		return nil, invalidf("An RSA key must be at least %d bits.", minRSABits)
	}
	if n.BitLen() > maxRSABits {
		return nil, invalidf("An RSA key of more than %d bits is not supported.", maxRSABits)
	}
	if !e.IsInt64() || e.Int64() != 65537 {
		return nil, invalidf("The RSA public exponent must be 65537.")
	}
	priv := &rsa.PrivateKey{PublicKey: rsa.PublicKey{N: n, E: int(e.Int64())}, D: d, Primes: []*big.Int{p, q}}
	if err := priv.Validate(); err != nil {
		return nil, invalidf("The RSA key is not consistent: its primes and exponents do not match its modulus.")
	}
	priv.Precompute()
	return priv, nil
}

// ImportPublicKey validates a public JWK (from a hosted project's signing-keys list) and returns a
// verify-only record. The algorithm follows the key: EC on P-256 is ES256, RSA is RS256.
func ImportPublicKey(ref string, raw json.RawMessage, existing *SigningSet, now time.Time) (SigningKeyRecord, error) {
	r := SigningKeyRecord{Ref: ref, PublicOnly: true, CreatedAt: now, UpdatedAt: now}
	var in jwkInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return r, invalidf("The public JWK is not a JSON object.")
	}
	if in.D != "" || in.P != "" || in.Q != "" || in.K != "" {
		return r, invalidf("That JWK holds private material; a trusted key must be public.")
	}
	switch in.Kty {
	case "EC":
		r.Algorithm = AlgES256
	case "RSA":
		r.Algorithm = AlgRS256
	case "OKP":
		return r, ErrEdDSANotAvailable
	default:
		return r, invalidf("A trusted key must be an EC or RSA public key.")
	}
	if in.Alg != "" && in.Alg != r.Algorithm {
		return r, invalidf("The key's alg %q does not match its key type.", in.Alg)
	}
	if in.Use != "" && in.Use != "sig" {
		return r, invalidf("The key's use must be \"sig\".")
	}
	r.ID = NewUUID()
	if in.Kid != "" {
		kid := strings.ToLower(in.Kid)
		if !ValidKeyID(kid) {
			return r, invalidf("The key's kid must be a uuid.")
		}
		if _, dup := existing.Record(kid); dup {
			return r, conflictf("A signing key with that kid exists.")
		}
		r.ID = kid
	}
	switch r.Algorithm {
	case AlgES256:
		x, err := decodeB64("x", in.X)
		if err != nil {
			return r, err
		}
		y, err := decodeB64("y", in.Y)
		if err != nil {
			return r, err
		}
		if in.Crv != "P-256" || len(x) != 32 || len(y) != 32 {
			return r, invalidf("An EC key must be on the curve P-256.")
		}
		pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append([]byte{4}, append(x, y...)...))
		if err != nil {
			return r, invalidf("The EC point is not on the curve P-256.")
		}
		r.PublicJWK = ecJWK(r.ID, pub, nil, opsVerify).json()
	case AlgRS256:
		nb, err := decodeB64("n", in.N)
		if err != nil {
			return r, err
		}
		eb, err := decodeB64("e", in.E)
		if err != nil {
			return r, err
		}
		n, e := new(big.Int).SetBytes(nb), new(big.Int).SetBytes(eb)
		if n.BitLen() < minRSABits || n.BitLen() > maxRSABits || !e.IsInt64() || e.Int64() != 65537 {
			return r, invalidf("An RSA key must have 2048 to 4096 bits and the exponent 65537.")
		}
		r.PublicJWK = rsaJWK(r.ID, &rsa.PublicKey{N: n, E: 65537}, nil, opsVerify).json()
	}
	return r, nil
}

// parseRecord parses the key material of a stored record and checks that it is what the record says.
func parseRecord(r SigningKeyRecord) (*parsedKey, error) {
	pk := &parsedKey{rec: r}
	if r.Legacy {
		if r.Algorithm != AlgHS256 || len(r.PrivateJWK) != 0 {
			return nil, fmt.Errorf("the legacy record must be HS256 and hold no key")
		}
		return pk, nil
	}
	switch r.Algorithm {
	case AlgES256, AlgRS256:
		if r.PublicOnly {
			var in jwkInput
			if err := json.Unmarshal(r.PublicJWK, &in); err != nil {
				return nil, fmt.Errorf("public JWK: %w", err)
			}
			pub, err := publicFromInput(r.Algorithm, in)
			if err != nil {
				return nil, err
			}
			pk.pub = pub
			return pk, nil
		}
		var in jwkInput
		if err := json.Unmarshal(r.PrivateJWK, &in); err != nil {
			return nil, fmt.Errorf("private JWK: %w", err)
		}
		if r.Algorithm == AlgES256 {
			d, err := decodeB64("d", in.D)
			if err != nil {
				return nil, err
			}
			priv, err := ecdsa.ParseRawPrivateKey(elliptic.P256(), d)
			if err != nil {
				return nil, fmt.Errorf("EC key: %w", err)
			}
			pk.signer, pk.pub = priv, &priv.PublicKey
		} else {
			priv, err := rsaFromInput(in)
			if err != nil {
				return nil, err
			}
			pk.signer, pk.pub = priv, &priv.PublicKey
		}
	case AlgHS256:
		var in jwkInput
		if err := json.Unmarshal(r.PrivateJWK, &in); err != nil {
			return nil, fmt.Errorf("private JWK: %w", err)
		}
		k, err := decodeB64("k", in.K)
		if err != nil || len(k) < minHS256Bytes {
			return nil, fmt.Errorf("HS256 key is missing or too short")
		}
		pk.hmac = k
	default:
		return nil, fmt.Errorf("unsupported algorithm %q", r.Algorithm)
	}
	return pk, nil
}

func publicFromInput(alg string, in jwkInput) (crypto.PublicKey, error) {
	switch alg {
	case AlgES256:
		x, err := decodeB64("x", in.X)
		if err != nil {
			return nil, err
		}
		y, err := decodeB64("y", in.Y)
		if err != nil {
			return nil, err
		}
		return ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append([]byte{4}, append(x, y...)...))
	default:
		nb, err := decodeB64("n", in.N)
		if err != nil {
			return nil, err
		}
		eb, err := decodeB64("e", in.E)
		if err != nil {
			return nil, err
		}
		return &rsa.PublicKey{N: new(big.Int).SetBytes(nb), E: int(new(big.Int).SetBytes(eb).Int64())}, nil
	}
}
