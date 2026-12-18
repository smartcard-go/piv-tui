package ui_test

import (
	"context"
	"strings"
	"testing"
	"time"
	"uuid"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/smartcard-go/piv"
	"github.com/smartcard-go/piv-tui/internal/carddata"
	"github.com/smartcard-go/piv-tui/internal/termimg"
	"github.com/smartcard-go/piv-tui/internal/ui"
	"github.com/smartcard-go/piv/pivtest"
)

type testBackend struct {
	card *pivtest.Card
	ch   chan ui.CardEvent
}

func (b *testBackend) Watch(_ context.Context) <-chan ui.CardEvent { return b.ch }
func (b *testBackend) Probe(ctx context.Context, r string) (*carddata.ProbeResult, error) {
	return carddata.Probe(ctx, r, b.card)
}
func (b *testBackend) ReadAll(ctx context.Context, r string, ref piv.Reference, pin []byte) (*carddata.Snapshot, error) {
	return carddata.ReadAll(ctx, r, b.card, ref, pin)
}

func TestDashboardLifecycle(t *testing.T) {
	card := pivtest.NewCard()
	card.SetPIN("123456", 3)
	card.GenerateKey(piv.SlotAuthentication, piv.ECCP256)
	card.SetCHUID(piv.CHUID{CardUUID: uuid.UUID{1, 2, 3, 4}, Expiry: time.Now().AddDate(2, 0, 0)})
	card.Set(piv.PrintedInformation{
		Name:                   "Svensson, Anna",
		EmployeeAffiliation:    "Employee",
		Expiry:                 time.Now().AddDate(2, 0, 0),
		AgencyCardSerialNumber: "998877",
		IssuerIdentification:   "ACME",
	})

	ch := make(chan ui.CardEvent, 4)
	defer close(ch)
	be := &testBackend{card: card, ch: ch}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	m := ui.New(ctx, be, termimg.ModeBlocks)
	m.Update(tea.WindowSizeMsg{Width: 120, Height: 40})

	if !strings.Contains(m.View(), "Waiting for a PIV card") {
		t.Fatalf("expected waiting view, got:\n%s", m.View())
	}

	// Start Init watcher and insert card.
	msgCh := make(chan tea.Msg, 32)
	spawn := func(cmd tea.Cmd) {
		if cmd == nil {
			return
		}
		go func() {
			msg := cmd()
			if msg == nil {
				return
			}
			if batch, ok := msg.(tea.BatchMsg); ok {
				for _, c := range batch {
					if c != nil {
						go func(fn tea.Cmd) {
							if sub := fn(); sub != nil {
								msgCh <- sub
							}
						}(c)
					}
				}
				return
			}
			msgCh <- msg
		}()
	}
	pumpUntil := func(want string) {
		t.Helper()
		deadline := time.After(3 * time.Second)
		for !strings.Contains(m.View(), want) {
			select {
			case msg := <-msgCh:
				_, next := m.Update(msg)
				spawn(next)
			case <-deadline:
				t.Fatalf("timed out waiting for %q; view:\n%s", want, m.View())
			}
		}
	}

	spawn(m.Init())
	ch <- ui.CardEvent{Reader: "Test Reader", Present: true}
	pumpUntil("PIV CARD DETECTED")

	// Enter PIN 123456 and press Enter.
	for _, r := range "123456" {
		m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	_, readCmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	spawn(readCmd)
	pumpUntil("SVENSSON, ANNA")

	if !strings.Contains(m.View(), "998877") {
		t.Fatalf("expected serial in mockup, got:\n%s", m.View())
	}

	// Remove card -> reset back to waiting state.
	ch <- ui.CardEvent{Reader: "Test Reader", Present: false}
	pumpUntil("Waiting for a PIV card")
}
