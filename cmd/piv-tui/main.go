package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/color"
	"math"
	"os"
	"time"
	"uuid"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/smartcard-go/jpeg2000"
	"github.com/smartcard-go/pcsc"
	"github.com/smartcard-go/piv"
	"github.com/smartcard-go/piv-tui/internal/carddata"
	"github.com/smartcard-go/piv-tui/internal/termimg"
	"github.com/smartcard-go/piv-tui/internal/ui"
	"github.com/smartcard-go/piv/biometric"
	"github.com/smartcard-go/piv/pivtest"
	"github.com/spf13/cobra"
)

var (
	version = "dev"
	commit  = "none"
)

type pcscBackend struct{}

func (pcscBackend) Watch(ctx context.Context) <-chan ui.CardEvent {
	ch := make(chan ui.CardEvent, 16)
	go func() {
		defer close(ch)
		for ev, err := range pcsc.Watch(ctx) {
			if err != nil {
				return
			}
			select {
			case ch <- ui.CardEvent{Reader: string(ev.Reader), Present: ev.Present()}:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch
}

func (pcscBackend) Probe(ctx context.Context, reader string) (*carddata.ProbeResult, error) {
	conn, err := pcsc.Reader(reader).Connect(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	return carddata.Probe(ctx, reader, conn)
}

func (pcscBackend) ReadAll(ctx context.Context, reader string, ref piv.Reference, pin []byte) (*carddata.Snapshot, error) {
	conn, err := pcsc.Reader(reader).Connect(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	return carddata.ReadAll(ctx, reader, conn, ref, pin)
}

type demoBackend struct {
	card *pivtest.Card
}

func newDemoBackend() (*demoBackend, error) {
	c := pivtest.NewCard()
	c.SetPIN("123456", 3)
	c.GenerateKey(piv.SlotAuthentication, piv.ECCP256)
	c.GenerateKey(piv.SlotSignature, piv.ECCP256)
	c.GenerateKey(piv.SlotKeyManagement, piv.ECCP256)
	c.SetCHUID(piv.CHUID{
		CardUUID: uuid.UUID{0x50, 0x77, 0x73, 0xa0, 0x99, 0xeb, 0x81, 0xd2, 0xf6, 0xaf, 0xbf, 0xc3, 0x95, 0xa0, 0x5f, 0xcf},
		Expiry:   time.Now().AddDate(4, 0, 0),
	})
	c.Set(piv.PrintedInformation{
		Name:                     "Lillthors, Christopher",
		EmployeeAffiliation:      "Employee",
		Expiry:                   time.Now().AddDate(4, 0, 0),
		AgencyCardSerialNumber:   "00042819",
		IssuerIdentification:     "SMARTCARD-GO",
		OrganizationAffiliation1: "Engineering",
		OrganizationAffiliation2: "Stockholm, SE",
	})
	if fi, err := makeDemoFacialImage(); err == nil {
		c.Set(fi)
	}
	return &demoBackend{card: c}, nil
}

func (d *demoBackend) Watch(ctx context.Context) <-chan ui.CardEvent {
	ch := make(chan ui.CardEvent, 2)
	go func() {
		defer close(ch)
		select {
		case <-time.After(300 * time.Millisecond):
			ch <- ui.CardEvent{Reader: "Virtual PIV Reader 00 00 (PIN: 123456)", Present: true}
		case <-ctx.Done():
			return
		}
		<-ctx.Done()
	}()
	return ch
}

func (d *demoBackend) Probe(ctx context.Context, reader string) (*carddata.ProbeResult, error) {
	return carddata.Probe(ctx, reader, d.card)
}

func (d *demoBackend) ReadAll(ctx context.Context, reader string, ref piv.Reference, pin []byte) (*carddata.Snapshot, error) {
	return carddata.ReadAll(ctx, reader, d.card, ref, pin)
}

func makeDemoFacialImage() (piv.FacialImage, error) {
	const w, h = 96, 128
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			// Soft blue-gray studio backdrop gradient.
			t := float64(y) / float64(h)
			bg := color.NRGBA{
				R: uint8(190 - 40*t),
				G: uint8(210 - 35*t),
				B: uint8(232 - 25*t),
				A: 255,
			}
			// Shoulders / jacket.
			dxS := float64(x-w/2) / 42.0
			dyS := float64(y-122) / 36.0
			if dxS*dxS+dyS*dyS < 1.0 {
				bg = color.NRGBA{R: 30, G: 58, B: 108, A: 255}
			}
			// Head silhouette.
			dxH := float64(x-w/2) / 22.0
			dyH := float64(y-54) / 28.0
			if dxH*dxH+dyH*dyH < 1.0 {
				bg = color.NRGBA{R: 235, G: 196, B: 164, A: 255}
				// Hair cap.
				if y < 44 && math.Abs(float64(x-w/2)) < 22 {
					bg = color.NRGBA{R: 78, G: 52, B: 36, A: 255}
				}
				// Eyes.
				if (math.Hypot(float64(x-40), float64(y-54)) < 2.6) || (math.Hypot(float64(x-56), float64(y-54)) < 2.6) {
					bg = color.NRGBA{R: 35, G: 45, B: 60, A: 255}
				}
				// Smile.
				if y >= 65 && y <= 67 && math.Abs(float64(x-48)) < 8 {
					bg = color.NRGBA{R: 165, G: 88, B: 82, A: 255}
				}
			}
			img.SetNRGBA(x, y, bg)
		}
	}
	var buf bytes.Buffer
	if err := jpeg2000.Encode(&buf, img, nil); err != nil {
		return piv.FacialImage{}, err
	}
	fac := makeFACRecord(w, h, 1, buf.Bytes())
	rec := biometric.Record{
		Header: biometric.Header{
			FormatOwner: biometric.OwnerINCITS,
		},
		Data: fac,
	}
	raw, err := rec.MarshalBinary()
	if err != nil {
		return piv.FacialImage{}, err
	}
	return piv.FacialImage{Record: raw}, nil
}

func makeFACRecord(w, h int, dataType byte, imgBytes []byte) []byte {
	total := 46 + len(imgBytes)
	b := make([]byte, total)
	copy(b[0:4], "FAC\x00")
	copy(b[4:8], "010\x00")
	binary.BigEndian.PutUint32(b[8:12], uint32(total))
	binary.BigEndian.PutUint16(b[12:14], 1)
	binary.BigEndian.PutUint32(b[14:18], uint32(20+12+len(imgBytes)))
	b[34] = 1 // full frontal
	b[35] = dataType
	binary.BigEndian.PutUint16(b[36:38], uint16(w))
	binary.BigEndian.PutUint16(b[38:40], uint16(h))
	b[40] = 1 // sRGB
	copy(b[46:], imgBytes)
	return b
}

func main() {
	var (
		imgModeStr string
		demo       bool
	)
	root := &cobra.Command{
		Use:   "piv-tui",
		Short: "Interactive Bubble Tea dashboard for PIV smartcards",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			mode, err := termimg.ParseMode(imgModeStr)
			if err != nil {
				return err
			}
			var backend ui.Backend = pcscBackend{}
			if demo {
				backend, err = newDemoBackend()
				if err != nil {
					return err
				}
			}
			m := ui.New(cmd.Context(), backend, mode)
			p := tea.NewProgram(m, tea.WithAltScreen())
			_, err = p.Run()
			fmt.Print(termimg.ClearOverlay())
			return err
		},
	}
	root.Flags().StringVar(&imgModeStr, "image-mode", "auto", "Portrait rendering mode: auto, kitty, iterm, sixel, blocks, off")
	root.Flags().BoolVar(&demo, "demo", false, "Run with an in-memory simulated PIV card (PIN: 123456)")
	root.AddCommand(&cobra.Command{
		Use:   "version",
		Short: "Print version information",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "piv-tui %s (%s)\n", version, commit)
			return err
		},
	})
	if err := root.Execute(); err != nil {
		os.Exit(1)
	}
}
