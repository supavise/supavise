// Command jwtool is the test helper of the signing-key spikes (tests/linux/spikes): it makes JWKs, signs
// and verifies tokens, reads a systemd environment file, starts a program with that environment plus
// overrides, and drives the two kinds of request loop the spikes measure. It uses the standard library
// only, so a spike needs no Python packages.
//
//	jwtool genjwk es256|rs256|eddsa|hs256 [-kid K] [-secret S]   private JWK (key_ops sign, verify)
//	jwtool pub [FILE]                                             public JWK of a private one (stdin if no file)
//	jwtool jwks FILE...                                           {"keys":[...]} of the JWK files
//	jwtool sign (-jwk FILE | -secret S) [-kid K] [-nokid] [-claims JSON | -from TOKEN] [-exp SECONDS]
//	jwtool decode TOKEN                                           header and payload, one JSON per line
//	jwtool verify -jwks FILE|URL TOKEN                            exit 0 when a key of the set verifies it
//	jwtool pkce                                                   "verifier challenge"
//	jwtool envget FILE KEY                                        a value of a systemd EnvironmentFile
//	jwtool exec FILE [K=V | -K]... -- CMD ARGS...                 run CMD with FILE's environment, K=V set, -K unset
//	jwtool loop -spec FILE [-rate N] [-duration D]                N requests per second; counts failures
//	jwtool poll -url U [-H 'k: v']... [-expect 200] [-interval D] [-timeout D]   time until the status changes
package main

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

var b64 = base64.RawURLEncoding

func die(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "jwtool: "+format+"\n", a...)
	os.Exit(1)
}

func main() {
	if len(os.Args) < 2 {
		die("a command is required")
	}
	args := os.Args[2:]
	switch os.Args[1] {
	case "genjwk":
		cmdGenJWK(args)
	case "pub":
		cmdPub(args)
	case "jwks":
		cmdJWKS(args)
	case "sign":
		cmdSign(args)
	case "decode":
		cmdDecode(args)
	case "verify":
		cmdVerify(args)
	case "pkce":
		cmdPKCE()
	case "envget":
		cmdEnvGet(args)
	case "exec":
		cmdExec(args)
	case "loop":
		cmdLoop(args)
	case "poll":
		cmdPoll(args)
	default:
		die("unknown command %q", os.Args[1])
	}
}

// ---- JWKs ----

type jwk map[string]any

func (k jwk) str(name string) string { s, _ := k[name].(string); return s }

func newKID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:])
}

func pad32(b []byte) []byte {
	if len(b) >= 32 {
		return b
	}
	return append(make([]byte, 32-len(b)), b...)
}

func cmdGenJWK(args []string) {
	fs := flag.NewFlagSet("genjwk", flag.ExitOnError)
	kid := fs.String("kid", "", "kid (a random UUID when empty)")
	secret := fs.String("secret", "", "hs256: the secret as text (random 32 bytes when empty)")
	_ = fs.Parse(reorder(args))
	if fs.NArg() != 1 {
		die("genjwk needs an algorithm")
	}
	if *kid == "" {
		*kid = newKID()
	}
	k := jwk{"kid": *kid, "use": "sig", "key_ops": []string{"sign", "verify"}, "ext": true}
	switch strings.ToLower(fs.Arg(0)) {
	case "es256":
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		must(err)
		k["kty"], k["alg"], k["crv"] = "EC", "ES256", "P-256"
		k["x"] = b64.EncodeToString(pad32(key.X.Bytes()))
		k["y"] = b64.EncodeToString(pad32(key.Y.Bytes()))
		k["d"] = b64.EncodeToString(pad32(key.D.Bytes()))
	case "rs256":
		key, err := rsa.GenerateKey(rand.Reader, 2048)
		must(err)
		key.Precompute()
		k["kty"], k["alg"] = "RSA", "RS256"
		k["n"] = b64.EncodeToString(key.N.Bytes())
		k["e"] = b64.EncodeToString(big.NewInt(int64(key.E)).Bytes())
		k["d"] = b64.EncodeToString(key.D.Bytes())
		k["p"] = b64.EncodeToString(key.Primes[0].Bytes())
		k["q"] = b64.EncodeToString(key.Primes[1].Bytes())
		k["dp"] = b64.EncodeToString(key.Precomputed.Dp.Bytes())
		k["dq"] = b64.EncodeToString(key.Precomputed.Dq.Bytes())
		k["qi"] = b64.EncodeToString(key.Precomputed.Qinv.Bytes())
	case "eddsa":
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		must(err)
		k["kty"], k["alg"], k["crv"] = "OKP", "EdDSA", "Ed25519"
		k["x"] = b64.EncodeToString(pub)
		k["d"] = b64.EncodeToString(priv.Seed())
	case "hs256":
		raw := []byte(*secret)
		if *secret == "" {
			raw = make([]byte, 32)
			_, _ = rand.Read(raw)
		}
		k["kty"], k["alg"] = "oct", "HS256"
		k["k"] = b64.EncodeToString(raw)
	default:
		die("unknown algorithm %q", fs.Arg(0))
	}
	printJSON(k)
}

func readJWK(path string) jwk {
	var data []byte
	var err error
	if path == "" || path == "-" {
		data, err = io.ReadAll(os.Stdin)
	} else {
		data, err = os.ReadFile(path)
	}
	must(err)
	var k jwk
	must(json.Unmarshal(data, &k))
	return k
}

func publicOf(k jwk) jwk {
	p := jwk{}
	for name, v := range k {
		switch name {
		case "d", "p", "q", "dp", "dq", "qi", "k", "key_ops":
		default:
			p[name] = v
		}
	}
	p["key_ops"] = []string{"verify"}
	return p
}

func cmdPub(args []string) {
	path := ""
	if len(args) > 0 {
		path = args[0]
	}
	k := readJWK(path)
	if k.str("kty") == "oct" {
		die("an oct key has no public half")
	}
	printJSON(publicOf(k))
}

func cmdJWKS(args []string) {
	keys := []jwk{}
	for _, f := range args {
		keys = append(keys, readJWK(f))
	}
	printJSON(map[string]any{"keys": keys})
}

func printJSON(v any) {
	b, err := json.Marshal(v)
	must(err)
	fmt.Println(string(b))
}

func must(err error) {
	if err != nil {
		die("%v", err)
	}
}

func bigOf(k jwk, name string) *big.Int {
	b, err := b64.DecodeString(k.str(name))
	must(err)
	return new(big.Int).SetBytes(b)
}

// ---- sign and verify ----

func signRaw(k jwk, secret, signingInput string) (alg string, sig []byte) {
	h := sha256.Sum256([]byte(signingInput))
	if secret != "" || k.str("kty") == "oct" {
		raw := []byte(secret)
		if secret == "" {
			var err error
			raw, err = b64.DecodeString(k.str("k"))
			must(err)
		}
		m := hmac.New(sha256.New, raw)
		m.Write([]byte(signingInput))
		return "HS256", m.Sum(nil)
	}
	switch k.str("kty") {
	case "EC":
		key := &ecdsa.PrivateKey{PublicKey: ecdsa.PublicKey{Curve: elliptic.P256(), X: bigOf(k, "x"), Y: bigOf(k, "y")}, D: bigOf(k, "d")}
		r, s, err := ecdsa.Sign(rand.Reader, key, h[:])
		must(err)
		return "ES256", append(pad32(r.Bytes()), pad32(s.Bytes())...)
	case "RSA":
		key := &rsa.PrivateKey{PublicKey: rsa.PublicKey{N: bigOf(k, "n"), E: int(bigOf(k, "e").Int64())}, D: bigOf(k, "d"),
			Primes: []*big.Int{bigOf(k, "p"), bigOf(k, "q")}}
		key.Precompute()
		sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, h[:])
		must(err)
		return "RS256", sig
	case "OKP":
		seed, err := b64.DecodeString(k.str("d"))
		must(err)
		return "EdDSA", ed25519.Sign(ed25519.NewKeyFromSeed(seed), []byte(signingInput))
	}
	die("cannot sign with a %q key", k.str("kty"))
	return "", nil
}

func cmdSign(args []string) {
	fs := flag.NewFlagSet("sign", flag.ExitOnError)
	jwkFile := fs.String("jwk", "", "private JWK file")
	secret := fs.String("secret", "", "HS256 secret as text")
	kid := fs.String("kid", "", "kid header (the JWK's own when empty)")
	nokid := fs.Bool("nokid", false, "no kid header")
	claims := fs.String("claims", "", "claims as JSON")
	from := fs.String("from", "", "take the claims of this token")
	exp := fs.Int("exp", 3600, "lifetime in seconds")
	_ = fs.Parse(reorder(args))
	var k jwk
	if *jwkFile != "" {
		k = readJWK(*jwkFile)
	} else if *secret == "" {
		die("sign needs -jwk or -secret")
	} else {
		k = jwk{}
	}
	c := map[string]any{"role": "authenticated", "aud": "authenticated", "iss": "supabase", "sub": "00000000-0000-4000-8000-000000000001"}
	if *from != "" {
		c = decodePart(*from, 1)
	}
	if *claims != "" {
		c = map[string]any{}
		must(json.Unmarshal([]byte(*claims), &c))
	}
	now := time.Now().Unix()
	c["iat"] = now
	c["exp"] = now + int64(*exp)
	header := map[string]any{"typ": "JWT"}
	id := *kid
	if id == "" && !*nokid {
		id = k.str("kid")
	}
	if *nokid {
		id = ""
	}
	if id != "" {
		header["kid"] = id
	}
	// The algorithm is set after the signature is made, but it is part of the input: decide it first.
	alg := map[string]string{"EC": "ES256", "RSA": "RS256", "OKP": "EdDSA", "oct": "HS256"}[k.str("kty")]
	if *secret != "" {
		alg = "HS256"
	}
	header["alg"] = alg
	hb, _ := json.Marshal(header)
	cb, _ := json.Marshal(c)
	input := b64.EncodeToString(hb) + "." + b64.EncodeToString(cb)
	got, sig := signRaw(k, *secret, input)
	if got != alg {
		die("internal: algorithm %s != %s", got, alg)
	}
	fmt.Println(input + "." + b64.EncodeToString(sig))
}

func decodePart(token string, i int) map[string]any {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) != 3 {
		die("not a JWT")
	}
	raw, err := b64.DecodeString(parts[i])
	must(err)
	m := map[string]any{}
	must(json.Unmarshal(raw, &m))
	return m
}

func cmdDecode(args []string) {
	if len(args) != 1 {
		die("decode needs a token")
	}
	printJSON(decodePart(args[0], 0))
	printJSON(decodePart(args[0], 1))
}

func cmdVerify(args []string) {
	fs := flag.NewFlagSet("verify", flag.ExitOnError)
	set := fs.String("jwks", "", "JWKS file or URL")
	_ = fs.Parse(reorder(args))
	if *set == "" || fs.NArg() != 1 {
		die("verify needs -jwks and a token")
	}
	var data []byte
	if strings.HasPrefix(*set, "http") {
		resp, err := http.Get(*set)
		must(err)
		defer resp.Body.Close()
		data, err = io.ReadAll(resp.Body)
		must(err)
	} else {
		var err error
		data, err = os.ReadFile(*set)
		must(err)
	}
	var doc struct{ Keys []jwk }
	must(json.Unmarshal(data, &doc))
	token := strings.TrimSpace(fs.Arg(0))
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		die("not a JWT")
	}
	hdr := decodePart(token, 0)
	sig, err := b64.DecodeString(parts[2])
	must(err)
	input := parts[0] + "." + parts[1]
	h := sha256.Sum256([]byte(input))
	for _, k := range doc.Keys {
		if kid, ok := hdr["kid"].(string); ok && k.str("kid") != kid {
			continue
		}
		ok := false
		switch k.str("kty") {
		case "EC":
			if hdr["alg"] == "ES256" && len(sig) == 64 {
				pub := &ecdsa.PublicKey{Curve: elliptic.P256(), X: bigOf(k, "x"), Y: bigOf(k, "y")}
				ok = ecdsa.Verify(pub, h[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:]))
			}
		case "RSA":
			if hdr["alg"] == "RS256" {
				pub := &rsa.PublicKey{N: bigOf(k, "n"), E: int(bigOf(k, "e").Int64())}
				ok = rsa.VerifyPKCS1v15(pub, crypto.SHA256, h[:], sig) == nil
			}
		case "OKP":
			if hdr["alg"] == "EdDSA" {
				x, err := b64.DecodeString(k.str("x"))
				must(err)
				ok = ed25519.Verify(ed25519.PublicKey(x), []byte(input), sig)
			}
		}
		if ok {
			fmt.Printf("verified alg=%v kid=%s\n", hdr["alg"], k.str("kid"))
			return
		}
	}
	fmt.Println("not verified")
	os.Exit(1)
}

func cmdPKCE() {
	v := make([]byte, 32)
	_, _ = rand.Read(v)
	verifier := b64.EncodeToString(v)
	sum := sha256.Sum256([]byte(verifier))
	fmt.Println(verifier, b64.EncodeToString(sum[:]))
}

// reorder moves flags in front of the positional arguments, so that `jwtool sign TOKEN -kid K` works like
// the flag package wants it (`-kid K TOKEN`).
func reorder(args []string) []string {
	var flags, rest []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			flags = append(flags, a)
			boolFlag := a == "-nokid"
			if !strings.Contains(a, "=") && !boolFlag && i+1 < len(args) {
				i++
				flags = append(flags, args[i])
			}
			continue
		}
		rest = append(rest, a)
	}
	return append(flags, rest...)
}

// ---- environment files ----

func parseEnvFile(path string) (map[string]string, []string) {
	data, err := os.ReadFile(path)
	must(err)
	out := map[string]string{}
	var order []string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || len(v) < 2 || v[0] != '"' || v[len(v)-1] != '"' {
			die("%s: malformed line %q", path, k)
		}
		v = v[1 : len(v)-1]
		var sb strings.Builder
		for i := 0; i < len(v); i++ {
			if v[i] == '\\' && i+1 < len(v) {
				i++
			}
			sb.WriteByte(v[i])
		}
		if _, seen := out[k]; !seen {
			order = append(order, k)
		}
		out[k] = sb.String()
	}
	return out, order
}

func cmdEnvGet(args []string) {
	if len(args) != 2 {
		die("envget needs a file and a key")
	}
	env, _ := parseEnvFile(args[0])
	v, ok := env[args[1]]
	if !ok {
		die("%s has no %s", args[0], args[1])
	}
	fmt.Print(v)
}

func cmdExec(args []string) {
	split := -1
	for i, a := range args {
		if a == "--" {
			split = i
			break
		}
	}
	if split < 1 || split == len(args)-1 {
		die("usage: exec FILE [K=V | -K]... -- CMD ARGS...")
	}
	env, _ := parseEnvFile(args[0])
	for _, o := range args[1:split] {
		if strings.HasPrefix(o, "-") {
			delete(env, o[1:])
			continue
		}
		k, v, ok := strings.Cut(o, "=")
		if !ok {
			die("override %q is not K=V or -K", o)
		}
		env[k] = v
	}
	environ := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
	for k, v := range env {
		environ = append(environ, k+"="+v)
	}
	bin, err := exec.LookPath(args[split+1])
	must(err)
	must(syscall.Exec(bin, args[split+1:], environ))
}

// ---- request loops ----

type reqSpec struct {
	Name    string            `json:"name"`
	Method  string            `json:"method"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers"`
	Body    string            `json:"body"`
}

func do(c *http.Client, r reqSpec) (int, error) {
	method := r.Method
	if method == "" {
		method = "GET"
	}
	req, err := http.NewRequest(method, r.URL, strings.NewReader(r.Body))
	if err != nil {
		return 0, err
	}
	for k, v := range r.Headers {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, nil
}

func cmdLoop(args []string) {
	fs := flag.NewFlagSet("loop", flag.ExitOnError)
	specFile := fs.String("spec", "", "JSON array of requests, used in turn")
	rate := fs.Int("rate", 20, "requests per second")
	dur := fs.Duration("duration", 15*time.Second, "how long")
	_ = fs.Parse(reorder(args))
	var specs []reqSpec
	data, err := os.ReadFile(*specFile)
	must(err)
	must(json.Unmarshal(data, &specs))
	if len(specs) == 0 {
		die("the spec has no requests")
	}
	c := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 64}}
	var mu sync.Mutex
	var wg sync.WaitGroup
	total, failed := 0, 0
	var lines []string
	start := time.Now()
	tick := time.NewTicker(time.Second / time.Duration(*rate))
	defer tick.Stop()
	for i := 0; time.Since(start) < *dur; i++ {
		<-tick.C
		spec := specs[i%len(specs)]
		wg.Add(1)
		go func(spec reqSpec) {
			defer wg.Done()
			at := time.Since(start)
			code, err := do(c, spec)
			mu.Lock()
			defer mu.Unlock()
			total++
			if err != nil || code < 200 || code > 299 {
				failed++
				lines = append(lines, fmt.Sprintf("LOOP-FAIL t=%dms name=%s code=%d err=%v", at.Milliseconds(), spec.Name, code, err))
			}
		}(spec)
	}
	wg.Wait()
	for _, l := range lines {
		fmt.Println(l)
	}
	fmt.Printf("LOOP total=%d failed=%d\n", total, failed)
}

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(s string) error { *m = append(*m, s); return nil }

func cmdPoll(args []string) {
	fs := flag.NewFlagSet("poll", flag.ExitOnError)
	url := fs.String("url", "", "URL")
	method := fs.String("method", "GET", "method")
	body := fs.String("body", "", "body")
	expect := fs.Int("expect", 200, "the status that holds until the change")
	interval := fs.Duration("interval", 50*time.Millisecond, "time between requests")
	timeout := fs.Duration("timeout", 60*time.Second, "give up after")
	var hs multi
	fs.Var(&hs, "H", "header 'k: v' (repeatable)")
	_ = fs.Parse(reorder(args))
	headers := map[string]string{}
	for _, h := range hs {
		k, v, _ := strings.Cut(h, ":")
		headers[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	c := &http.Client{Timeout: 10 * time.Second}
	start := time.Now()
	for time.Since(start) < *timeout {
		code, err := do(c, reqSpec{Method: *method, URL: *url, Headers: headers, Body: *body})
		if err == nil && code != *expect {
			fmt.Printf("POLL elapsed_ms=%d code=%d\n", time.Since(start).Milliseconds(), code)
			return
		}
		time.Sleep(*interval)
	}
	fmt.Printf("POLL timeout after_ms=%d\n", time.Since(start).Milliseconds())
	os.Exit(1)
}
