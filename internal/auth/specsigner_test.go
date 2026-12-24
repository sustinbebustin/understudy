package auth_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"
)

// This file is a second SigV4, written from the specification alone
// (https://docs.aws.amazon.com/IAM/latest/UserGuide/reference_sigv-create-signed-request.html,
// https://docs.aws.amazon.com/AmazonS3/latest/API/sig-v4-header-based-auth.html)
// over the bytes of an HTTP/1.1 request, so the tests can compare package
// auth with something other than itself. It shares no code with it.

// specParam is a decoded query parameter or a header line.
type specParam struct{ name, value string }

// specCredential is a key and the scope it signs in.
type specCredential struct{ key, secret, date, region, service string }

func (c specCredential) scope() string {
	return c.date + "/" + c.region + "/" + c.service + "/aws4_request"
}

// specEncode is the specification's UriEncode: every byte but A-Z a-z 0-9
// - . _ ~ becomes %XY in uppercase hex.
func specEncode(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		if strings.IndexByte("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~", c) >= 0 {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		if c < 0x10 {
			b.WriteByte('0')
		}
		b.WriteString(strings.ToUpper(strconv.FormatInt(int64(c), 16)))
	}
	return b.String()
}

// specDecode undoes %XY and '+', reporting false for a broken escape.
func specDecode(s string) (string, bool) {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '+':
			b.WriteByte(' ')
		case '%':
			if i+2 >= len(s) {
				return "", false
			}
			v, err := strconv.ParseUint(s[i+1:i+3], 16, 8)
			if err != nil {
				return "", false
			}
			b.WriteByte(byte(v))
			i += 2
		default:
			b.WriteByte(s[i])
		}
	}
	return b.String(), true
}

// specPath is the canonical URI of the escaped path sent: S3's is the path
// itself, any other service's is normalized and encoded once more.
func specPath(sent, service string) string {
	if service == "s3" {
		return sent
	}
	var kept []string
	for part := range strings.SplitSeq(sent, "/") {
		if part == ".." && len(kept) > 0 {
			kept = kept[:len(kept)-1]
		}
		if part != "" && part != "." && part != ".." {
			kept = append(kept, specEncode(part))
		}
	}
	out := "/" + strings.Join(kept, "/")
	if len(kept) > 0 && strings.HasSuffix(sent, "/") {
		out += "/"
	}
	return out
}

func specQuery(params []specParam) string {
	encoded := make([]specParam, len(params))
	for i, p := range params {
		encoded[i] = specParam{specEncode(p.name), specEncode(p.value)}
	}
	slices.SortFunc(encoded, func(a, b specParam) int {
		if c := strings.Compare(a.name, b.name); c != 0 {
			return c
		}
		return strings.Compare(a.value, b.value)
	})
	pairs := make([]string, len(encoded))
	for i, p := range encoded {
		pairs[i] = p.name + "=" + p.value
	}
	return strings.Join(pairs, "&")
}

// specTrim is the specification's Trim: no space around the value, runs of
// spaces inside it as one.
func specTrim(v string) string {
	v = strings.Trim(v, " \t")
	for strings.Contains(v, "  ") {
		v = strings.ReplaceAll(v, "  ", " ")
	}
	return v
}

// specHeader joins every line of the lowercase header name with commas.
func specHeader(headers []specParam, name string) (string, bool) {
	var values []string
	for _, h := range headers {
		if strings.EqualFold(h.name, name) {
			values = append(values, specTrim(h.value))
		}
	}
	return strings.Join(values, ","), values != nil
}

func specHMAC(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

func specHex(b []byte) string { return hex.EncodeToString(b) }

func specHash(b []byte) string {
	sum := sha256.Sum256(b)
	return specHex(sum[:])
}

// specSignature signs a request whose canonical parts are given.
func specSignature(c specCredential, stamp, method, path, query string, headers []specParam, signed []string, payload string) string {
	lines := make([]string, 0, len(signed)+6)
	lines = append(lines, method, path, query)
	for _, name := range signed {
		v, _ := specHeader(headers, name)
		lines = append(lines, name+":"+v)
	}
	lines = append(lines, "", strings.Join(signed, ";"), payload)
	sts := strings.Join([]string{"AWS4-HMAC-SHA256", stamp, c.scope(), specHash([]byte(strings.Join(lines, "\n")))}, "\n")
	key := []byte("AWS4" + c.secret)
	for _, part := range []string{c.date, c.region, c.service, "aws4_request"} {
		key = specHMAC(key, part)
	}
	return specHex(specHMAC(key, sts))
}

// specWire is an HTTP/1.1 request split at its framing.
type specWire struct {
	method, path, query string
	headers             []specParam
	body                []byte
}

var errNotHTTP = errors.New("not an HTTP/1.1 request")

// splitWire splits raw as RFC 9112 lets a server: a line may end in a bare
// LF, a line starting with a space or tab continues the one before, and the
// body is as long as Content-Length says, empty without one.
func splitWire(raw []byte) (specWire, error) {
	var lines []string
	rest := string(raw)
	for {
		line, after, ok := strings.Cut(rest, "\n")
		if !ok {
			return specWire{}, errNotHTTP
		}
		rest = after
		line = strings.TrimSuffix(line, "\r")
		if line == "" {
			break
		}
		if len(lines) > 1 && strings.TrimLeft(line, " \t") != line {
			lines[len(lines)-1] = specTrim(lines[len(lines)-1]) + " " + strings.Trim(line, " \t")
			continue
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return specWire{}, errNotHTTP
	}
	method, after, _ := strings.Cut(lines[0], " ")
	target, _, ok := strings.Cut(after, " ")
	if !ok {
		return specWire{}, errNotHTTP
	}
	w := specWire{method: method}
	w.path, w.query, _ = strings.Cut(target, "?")
	for _, line := range lines[1:] {
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			return specWire{}, errNotHTTP
		}
		w.headers = append(w.headers, specParam{name, value})
	}
	if length, ok := specHeader(w.headers, "content-length"); ok {
		n, err := strconv.ParseUint(length, 10, 31)
		if err != nil || int(n) > len(rest) {
			return specWire{}, errNotHTTP
		}
		w.body = []byte(rest[:n])
	}
	return w, nil
}

func (w specWire) params() ([]specParam, bool) {
	var out []specParam
	for part := range strings.SplitSeq(w.query, "&") {
		if part == "" {
			continue
		}
		k, v, _ := strings.Cut(part, "=")
		name, ok1 := specDecode(k)
		value, ok2 := specDecode(v)
		if !ok1 || !ok2 {
			return nil, false
		}
		out = append(out, specParam{name, value})
	}
	return out, true
}

// unsignedAmz reports whether w carries an x-amz-* header outside signed
// that S3 refuses: all but the SSE-C key and its MD5 (s3-ssec-object-lock.md
// 3.10).
func (w specWire) unsignedAmz(signed []string) bool {
	return slices.ContainsFunc(w.headers, func(h specParam) bool {
		name := strings.ToLower(h.name)
		exempt := name == "x-amz-server-side-encryption-customer-key" || name == "x-amz-server-side-encryption-customer-key-md5"
		return strings.HasPrefix(name, "x-amz-") && !exempt && !slices.Contains(signed, name)
	})
}

// specClaim is what a signed request says about its signature.
type specClaim struct{ credential, signed, signature, stamp string }

// specAccepts is the specification's verdict on the header-signed or
// presigned request in raw, for a server that knows only the pair key and
// secret and whose clock reads now.
func specAccepts(raw []byte, key, secret string, now time.Time) bool {
	w, err := splitWire(raw)
	if err != nil {
		return false
	}
	params, ok := w.params()
	if !ok {
		return false
	}
	var claim specClaim
	payload := specHash(w.body)
	authz, header := specHeader(w.headers, "authorization")
	if header {
		claim, ok = headerClaim(authz)
		claim.stamp, _ = specHeader(w.headers, "x-amz-date")
		if sent, declared := specHeader(w.headers, "x-amz-content-sha256"); declared {
			if sent != "UNSIGNED-PAYLOAD" && sent != payload {
				return false
			}
			payload = sent
		}
	} else {
		claim, params, ok = queryClaim(params)
	}
	scope := strings.Split(claim.credential, "/")
	if !ok || len(scope) != 5 || scope[0] != key || scope[4] != "aws4_request" {
		return false
	}
	c := specCredential{key: key, secret: secret, date: scope[1], region: scope[2], service: scope[3]}
	if !header && c.service == "s3" {
		payload = "UNSIGNED-PAYLOAD"
	}
	stamp, err := time.Parse("20060102T150405Z", claim.stamp)
	if err != nil || len(claim.stamp) != 16 || stamp.Sub(now).Abs() > 15*time.Minute || !strings.HasPrefix(claim.stamp, c.date) {
		return false
	}
	signed := strings.Split(claim.signed, ";")
	// What a JSON or Query service answers a header-signed request with an
	// unsigned x-amz-* header is not recorded, so auth does not refuse it
	// (package auth's doc); neither does this verifier.
	checksUnsigned := !header || c.service == "s3"
	if !slices.Contains(signed, "host") || checksUnsigned && w.unsignedAmz(signed) {
		return false
	}
	return claim.signature == specSignature(c, claim.stamp, w.method, specPath(w.path, c.service), specQuery(params), w.headers, signed, payload)
}

func headerClaim(authz string) (specClaim, bool) {
	rest, ok := strings.CutPrefix(authz, "AWS4-HMAC-SHA256 ")
	fields := map[string]string{}
	for part := range strings.SplitSeq(rest, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(part), "=")
		fields[k] = v
	}
	return specClaim{credential: fields["Credential"], signed: fields["SignedHeaders"], signature: fields["Signature"]}, ok
}

// queryClaim reads the presigned form and returns the parameters its
// signature covers: all but X-Amz-Signature.
func queryClaim(params []specParam) (specClaim, []specParam, bool) {
	fields := map[string]string{}
	var covered []specParam
	for _, p := range params {
		if _, repeated := fields[p.name]; !repeated {
			fields[p.name] = p.value
		}
		if p.name != "X-Amz-Signature" {
			covered = append(covered, p)
		}
	}
	ok := fields["X-Amz-Algorithm"] == "AWS4-HMAC-SHA256" && fields["X-Amz-Expires"] != ""
	return specClaim{credential: fields["X-Amz-Credential"], signed: fields["X-Amz-SignedHeaders"], signature: fields["X-Amz-Signature"], stamp: fields["X-Amz-Date"]}, covered, ok
}
