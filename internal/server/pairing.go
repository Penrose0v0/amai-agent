package server

import (
	"context"
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
)

// Pairing lets a client on another device get access without anybody copying a
// token. The client says hello, this machine shows a short code, and the user
// types it into the client. Both sides then prove to each other that they know
// the code, bound to the certificate the client saw: with somebody in between,
// the proofs do not match. The code itself is never sent.
//
// The proofs are those with which Amai pairs its own devices, checked against
// the same test vectors (testdata/pairing-proofs.json). A code has 40 bits, is
// valid for minutes and for three attempts, and working one out from a proof
// takes 200,000 rounds of PBKDF2 per guess.
const (
	pairingProtocol   = "amai-pair-v1"
	pairingIterations = 200_000
	pairingTTL        = 5 * time.Minute
	pairingAttempts   = 3
	pairingOpen       = 3  // requests at a time
	pairingRate       = 10 // requests in pairingWindow
	pairingWindow     = 10 * time.Minute
	nonceSize         = 32
)

var (
	errPairingBusy   = errors.New("too many pairing requests, try again in a few minutes")
	errPairingClosed = errors.New("this pairing request has ended, start again")
)

var crockford = base32.NewEncoding("0123456789ABCDEFGHJKMNPQRSTVWXYZ").WithPadding(base32.NoPadding)

// PairingRequest is a client that wants access, as shown on this machine.
type PairingRequest struct {
	ID      string    `json:"id"`
	Name    string    `json:"name"` // as the client calls itself
	Code    string    `json:"code"`
	Expires time.Time `json:"expires"`

	tokenHash, clientNonce, ownNonce []byte
	attempts                         int
	end                              context.CancelFunc // closes the dialog that shows the code
}

// pairing holds the open requests of a listener.
type pairing struct {
	fingerprint []byte // of our certificate
	clients     Clients
	// show displays a code until ctx ends and reports if the user refused.
	show func(ctx context.Context, name, code string) (refused bool)

	mu     sync.Mutex
	open   []*PairingRequest
	recent []time.Time
}

func (p *pairing) sweep(now time.Time) {
	p.open = slices.DeleteFunc(p.open, func(r *PairingRequest) bool {
		if now.Before(r.Expires) {
			return false
		}
		r.end()
		return true
	})
	p.recent = slices.DeleteFunc(p.recent, func(at time.Time) bool { return now.Sub(at) > pairingWindow })
}

func (p *pairing) list() []PairingRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sweep(time.Now())
	out := []PairingRequest{}
	for _, r := range p.open {
		out = append(out, *r)
	}
	return out
}

func (p *pairing) request(ctx context.Context, name string, tokenHash, nonce []byte) (*PairingRequest, error) {
	name = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsPrint(r) && !unicode.Is(unicode.Bidi_Control, r) {
			return r
		}
		return -1
	}, name))
	if name == "" || len(name) > 100 || len(tokenHash) != sha256.Size || len(nonce) != nonceSize {
		return nil, errBadRequest
	}
	raw := make([]byte, 5+nonceSize)
	_, _ = rand.Read(raw) // never fails since Go 1.24
	code := crockford.EncodeToString(raw[:5])
	now := time.Now()

	p.mu.Lock()
	defer p.mu.Unlock()
	p.sweep(now)
	p.open = slices.DeleteFunc(p.open, func(r *PairingRequest) bool { // the same client starts again
		if !slices.Equal(r.tokenHash, tokenHash) {
			return false
		}
		r.end()
		return true
	})
	if len(p.open) >= pairingOpen || len(p.recent) >= pairingRate {
		return nil, errPairingBusy
	}
	p.recent = append(p.recent, now)
	ctx, end := context.WithDeadline(ctx, now.Add(pairingTTL))
	r := &PairingRequest{ID: rand.Text(), Name: name, Code: code[:4] + "-" + code[4:], Expires: now.Add(pairingTTL),
		tokenHash: tokenHash, clientNonce: nonce, ownNonce: raw[5:], end: end}
	p.open = append(p.open, r)
	if p.show != nil {
		go func() {
			if p.show(ctx, r.Name, r.Code) && ctx.Err() == nil {
				p.close(r)
			}
		}()
	}
	return r, nil
}

func (p *pairing) close(r *PairingRequest) {
	p.mu.Lock()
	defer p.mu.Unlock()
	r.end()
	p.open = slices.DeleteFunc(p.open, func(o *PairingRequest) bool { return o == r })
}

// complete checks a client's proof. If it is right, the client is let in and
// gets our own proof; if not, it learns how many attempts are left.
func (p *pairing) complete(id string, proof []byte) (c Client, own []byte, left int, err error) {
	p.mu.Lock()
	p.sweep(time.Now())
	i := slices.IndexFunc(p.open, func(r *PairingRequest) bool { return r.ID == id })
	if i < 0 {
		p.mu.Unlock()
		return c, nil, 0, errPairingClosed
	}
	r := p.open[i]
	r.attempts++ // counted before it is checked, so that parallel attempts gain nothing
	left = pairingAttempts - r.attempts
	p.mu.Unlock()
	if left < 0 {
		p.close(r)
		return c, nil, 0, errPairingClosed
	}
	key, err := pairingKey(r.Code, p.fingerprint, r.tokenHash, r.ID, r.clientNonce, r.ownNonce)
	if err != nil {
		return c, nil, left, err
	}
	if !hmac.Equal(proof, pairingProof(key, "device", "")) {
		if left == 0 {
			p.close(r)
		}
		return c, nil, left, nil
	}
	p.mu.Lock()
	still := slices.Contains(p.open, r)
	p.mu.Unlock()
	if !still {
		return c, nil, 0, errPairingClosed
	}
	p.close(r)
	if c, err = p.clients.add(r.Name, r.tokenHash); err != nil {
		return c, nil, 0, err
	}
	return c, pairingProof(key, "hub", c.ID), 0, nil
}

func pairingKey(code string, fingerprint, clientKey []byte, id string, clientNonce, ownNonce []byte) ([]byte, error) {
	h := sha256.New()
	for _, part := range [][]byte{[]byte(pairingProtocol), fingerprint, clientKey, []byte(id), clientNonce, ownNonce} {
		h.Write(binary.BigEndian.AppendUint32(nil, uint32(len(part))))
		h.Write(part)
	}
	return pbkdf2.Key(sha256.New, normalizeCode(code), h.Sum(nil), pairingIterations, sha256.Size)
}

func pairingProof(key []byte, side, clientID string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(pairingProtocol + " " + side))
	if side == "hub" {
		mac.Write([]byte("\x00" + clientID))
	}
	return mac.Sum(nil)
}

// normalizeCode forgives what is easily mistyped.
func normalizeCode(code string) string {
	return strings.NewReplacer("-", "", " ", "", "O", "0", "I", "1", "L", "1").Replace(strings.ToUpper(code))
}

func (p *pairing) handle(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/pair", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Name      string `json:"name"`
			TokenHash string `json:"token_sha256"`
			Nonce     []byte `json:"nonce"`
		}
		if err := read(w, r, 4<<10, &in); err != nil {
			fail(w, err)
			return
		}
		hash, _ := hex.DecodeString(in.TokenHash) // a wrong length is refused below
		req, err := p.request(context.WithoutCancel(r.Context()), in.Name, hash, in.Nonce)
		if err != nil {
			fail(w, err)
			return
		}
		reply(w, http.StatusCreated, map[string]any{"id": req.ID, "nonce": req.ownNonce, "expires_in": int(pairingTTL.Seconds())})
	})
	mux.HandleFunc("POST /v1/pair/{id}", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Proof []byte `json:"proof"`
		}
		if err := read(w, r, 4<<10, &in); err != nil {
			fail(w, err)
			return
		}
		c, own, left, err := p.complete(r.PathValue("id"), in.Proof)
		switch {
		case err != nil:
			fail(w, err)
		case own == nil:
			reply(w, http.StatusForbidden, map[string]any{"error": problem{Code: "wrong_code", Message: "that is not the code"}, "attempts_left": left})
		default:
			reply(w, http.StatusOK, map[string]any{"client": c.ID, "proof": own})
		}
	})
}
