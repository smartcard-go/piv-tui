// Package carddata reads and models all public and PIN-protected information
// from a PIV card (NIST SP 800-73-5), including decoding the facial portrait.
package carddata

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/x509"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg" // JPEG portraits
	"time"
	"uuid"

	_ "github.com/smartcard-go/jpeg2000" // JPEG 2000 portraits
	"github.com/smartcard-go/piv"
)

// ProbeResult is the unauthenticated metadata read when a PIV card is inserted.
type ProbeResult struct {
	Reader      string
	Application piv.Application
	PrimaryPIN  piv.Reference
	PINStatus   piv.VerificationStatus
	CardUUID    uuid.UUID
	Discovery   *piv.Discovery
}

// SlotInfo summarizes a populated PIV certificate slot.
type SlotInfo struct {
	Slot      piv.Slot
	Name      string
	Algorithm string
	Subject   string
	Issuer    string
	Serial    string
	NotBefore time.Time
	NotAfter  time.Time
}

// AccessInfo summarizes a PIN/PUK reference status.
type AccessInfo struct {
	Reference piv.Reference
	Name      string
	Status    piv.VerificationStatus
}

// Snapshot holds all information read from a PIV card.
type Snapshot struct {
	Reader          string
	Unlocked        bool
	ReadAt          time.Time
	Application     piv.Application
	Discovery       *piv.Discovery
	CHUID           *piv.CHUID
	CCC             *piv.CapabilityContainer
	KeyHistory      *piv.KeyHistory
	Printed         *piv.PrintedInformation
	Portrait        image.Image
	PortraitFormat  string
	PortraitSigned  bool
	PortraitErr     string
	HasFingerprints bool
	HasIris         bool
	HasSecurityObj  bool
	Access          []AccessInfo
	Slots           []SlotInfo
}

// Clear wipes references to sensitive card data when the card is removed.
func (s *Snapshot) Clear() {
	if s == nil {
		return
	}
	*s = Snapshot{}
}

// Probe checks whether a connected transport holds a PIV application and reads
// its unauthenticated metadata (PIN reference, retry counter, CHUID UUID).
func Probe[T piv.Transmitter](ctx context.Context, reader string, tr piv.Transport[T]) (*ProbeResult, error) {
	return piv.Do(ctx, tr, func(c *piv.Card) (*ProbeResult, error) {
		res := &ProbeResult{
			Reader:      reader,
			Application: c.Application(),
			PrimaryPIN:  piv.ApplicationPIN,
		}
		if d, err := c.Discovery(ctx); err == nil {
			res.Discovery = d
		}
		if ref, err := c.PrimaryPIN(ctx); err == nil {
			res.PrimaryPIN = ref
		}
		if st, err := c.VerificationStatus(ctx, res.PrimaryPIN); err == nil {
			res.PINStatus = st
		}
		if ch, err := c.CHUID(ctx); err == nil {
			res.CardUUID = ch.CardUUID
		}
		return res, nil
	})
}

// ReadAll reads all accessible PIV objects and certificates. If pin is
// non-empty, it verifies primaryRef first (and zeroes pin).
func ReadAll[T piv.Transmitter](ctx context.Context, reader string, tr piv.Transport[T], primaryRef piv.Reference, pin []byte) (*Snapshot, error) {
	defer clear(pin)
	if primaryRef == 0 {
		primaryRef = piv.ApplicationPIN
	}
	return piv.Do(ctx, tr, func(c *piv.Card) (*Snapshot, error) {
		snap := &Snapshot{
			Reader:      reader,
			ReadAt:      time.Now(),
			Application: c.Application(),
		}
		if len(pin) > 0 {
			if err := c.VerifyPIN(ctx, primaryRef, pin); err != nil {
				return nil, err
			}
			snap.Unlocked = true
		}

		if d, err := c.Discovery(ctx); err == nil {
			snap.Discovery = d
		}
		if ch, err := c.CHUID(ctx); err == nil {
			snap.CHUID = ch
		}
		if ccc, err := c.Get[piv.CapabilityContainer](ctx); err == nil {
			snap.CCC = ccc
		}
		if kh, err := c.Get[piv.KeyHistory](ctx); err == nil {
			snap.KeyHistory = kh
		}
		if pi, err := c.Get[piv.PrintedInformation](ctx); err == nil {
			snap.Printed = pi
		}
		if fi, err := c.Get[piv.FacialImage](ctx); err == nil {
			rec, err := fi.CBEFF()
			if err != nil {
				snap.PortraitErr = err.Error()
			} else {
				snap.PortraitSigned = len(rec.SignatureBlock) > 0
				fac, err := rec.Facial()
				if err != nil {
					snap.PortraitErr = err.Error()
				} else if len(fac.Images) > 0 {
					img, format, err := image.Decode(bytes.NewReader(fac.Images[0].Image))
					if err != nil {
						snap.PortraitErr = err.Error()
					} else {
						snap.Portrait = img
						snap.PortraitFormat = format
					}
				}
			}
		}
		if _, err := c.Get[piv.Fingerprints](ctx); err == nil {
			snap.HasFingerprints = true
		}
		if _, err := c.Get[piv.IrisImages](ctx); err == nil {
			snap.HasIris = true
		}
		if _, err := c.Get[piv.SecurityObject](ctx); err == nil {
			snap.HasSecurityObj = true
		}

		refs := []piv.Reference{piv.ApplicationPIN}
		if snap.Discovery != nil && snap.Discovery.GlobalPIN {
			refs = append([]piv.Reference{piv.GlobalPIN}, refs...)
		}
		refs = append(refs, piv.PUK)
		for _, ref := range refs {
			if st, err := c.VerificationStatus(ctx, ref); err == nil {
				snap.Access = append(snap.Access, AccessInfo{
					Reference: ref,
					Name:      ref.Name(),
					Status:    st,
				})
			}
		}

		for slot := range piv.Slots() {
			cert, err := c.Certificate(ctx, slot)
			if err != nil {
				if errors.Is(err, piv.ErrNotFound) || errors.Is(err, piv.ErrEmpty) {
					continue
				}
				continue
			}
			snap.Slots = append(snap.Slots, SlotInfo{
				Slot:      slot,
				Name:      slot.Name(),
				Algorithm: pubKeyName(cert),
				Subject:   cert.Subject.String(),
				Issuer:    cert.Issuer.String(),
				Serial:    fmt.Sprintf("%X", cert.SerialNumber),
				NotBefore: cert.NotBefore,
				NotAfter:  cert.NotAfter,
			})
		}
		return snap, nil
	})
}

func pubKeyName(c *x509.Certificate) string {
	switch k := c.PublicKey.(type) {
	case *ecdsa.PublicKey:
		return fmt.Sprintf("ECC %s", k.Curve.Params().Name)
	case *rsa.PublicKey:
		return fmt.Sprintf("RSA-%d", k.N.BitLen())
	case ed25519.PublicKey:
		return "Ed25519"
	default:
		return c.PublicKeyAlgorithm.String()
	}
}
