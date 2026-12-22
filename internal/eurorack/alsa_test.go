package eurorack

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeALSA struct {
	devSndDir     string
	procAsoundDir string
}

func newFakeALSA(t *testing.T) *fakeALSA {
	t.Helper()
	root := t.TempDir()
	devSndDir := filepath.Join(root, "dev", "snd")
	procAsoundDir := filepath.Join(root, "proc", "asound")
	if err := os.MkdirAll(devSndDir, 0o755); err != nil {
		t.Fatalf("mkdir dev/snd: %v", err)
	}
	if err := os.MkdirAll(procAsoundDir, 0o755); err != nil {
		t.Fatalf("mkdir proc/asound: %v", err)
	}
	return &fakeALSA{
		devSndDir:     devSndDir,
		procAsoundDir: procAsoundDir,
	}
}

func (f *fakeALSA) probe(midiFilter, audioFilter string, pollInterval, timeout time.Duration) *ALSAProbe {
	return &ALSAProbe{
		DevSndDir:         f.devSndDir,
		ProcAsoundDir:     f.procAsoundDir,
		MIDIDeviceFilter:  midiFilter,
		AudioDeviceFilter: audioFilter,
		PollInterval:      pollInterval,
		Timeout:           timeout,
	}
}

func (f *fakeALSA) writeFile(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), 0o644)
}

func (f *fakeALSA) addDevNode(name string) error {
	return f.writeFile(filepath.Join(f.devSndDir, name), "")
}

func (f *fakeALSA) addCardDir(cardIdx int, id string, usb bool, usbid string) error {
	cardDir := filepath.Join(f.procAsoundDir, fmt.Sprintf("card%d", cardIdx))
	if err := os.MkdirAll(cardDir, 0o755); err != nil {
		return err
	}
	if id != "" {
		if err := f.writeFile(filepath.Join(cardDir, "id"), id+"\n"); err != nil {
			return err
		}
	}
	if usb {
		if usbid == "" {
			usbid = "1234:5678"
		}
		if err := f.writeFile(filepath.Join(cardDir, "usbid"), usbid+"\n"); err != nil {
			return err
		}
	}
	return nil
}

func (f *fakeALSA) addMIDIInfo(cardIdx, midiIdx int, content string) error {
	path := filepath.Join(f.procAsoundDir, fmt.Sprintf("card%d", cardIdx), fmt.Sprintf("midi%d", midiIdx))
	return f.writeFile(path, content)
}

func (f *fakeALSA) setCardsFile(content string) error {
	return f.writeFile(filepath.Join(f.procAsoundDir, "cards"), content)
}

func (f *fakeALSA) mustAddDevNode(t *testing.T, name string) {
	t.Helper()
	if err := f.addDevNode(name); err != nil {
		t.Fatalf("addDevNode(%q): %v", name, err)
	}
}

func (f *fakeALSA) mustAddCardDir(t *testing.T, cardIdx int, id string, usb bool, usbid string) {
	t.Helper()
	if err := f.addCardDir(cardIdx, id, usb, usbid); err != nil {
		t.Fatalf("addCardDir(%d): %v", cardIdx, err)
	}
}

func (f *fakeALSA) mustAddMIDIInfo(t *testing.T, cardIdx, midiIdx int, content string) {
	t.Helper()
	if err := f.addMIDIInfo(cardIdx, midiIdx, content); err != nil {
		t.Fatalf("addMIDIInfo(%d, %d): %v", cardIdx, midiIdx, err)
	}
}

func (f *fakeALSA) mustSetCardsFile(t *testing.T, content string) {
	t.Helper()
	if err := f.setCardsFile(content); err != nil {
		t.Fatalf("setCardsFile: %v", err)
	}
}

func TestWaitForUSBMIDIOut_Immediate(t *testing.T) {
	fs := newFakeALSA(t)
	fs.mustAddCardDir(t, 1, "MIDITHING", true, "cafe:0002")
	fs.mustAddMIDIInfo(t, 1, 0, "Befaco MIDI Thing V2\n\nOutput 0\n  Tx bytes     : 0\n")
	fs.mustAddDevNode(t, "midiC1D0")

	p := fs.probe("", "", 15*time.Millisecond, 200*time.Millisecond)

	dev, ok := p.HasUSBMIDIOut()
	if !ok {
		t.Fatalf("HasUSBMIDIOut() = (%q, false), want true", dev)
	}
	if !strings.Contains(dev, "midiC1D0") {
		t.Errorf("HasUSBMIDIOut() device = %q, want substring %q", dev, "midiC1D0")
	}

	got, err := p.WaitForUSBMIDIOut(context.Background())
	if err != nil {
		t.Fatalf("WaitForUSBMIDIOut() unexpected error: %v", err)
	}
	if !strings.Contains(got, "midiC1D0") {
		t.Errorf("WaitForUSBMIDIOut() = %q, want substring %q", got, "midiC1D0")
	}
}

func TestWaitForUSBMIDIOut_DelayedEnumeration(t *testing.T) {
	fs := newFakeALSA(t)
	p := fs.probe("", "", 15*time.Millisecond, 500*time.Millisecond)

	errCh := make(chan error, 1)
	go func() {
		time.Sleep(35 * time.Millisecond)
		if err := fs.addCardDir(2, "MIDITHING", true, "cafe:0002"); err != nil {
			errCh <- err
			return
		}
		if err := fs.addMIDIInfo(2, 0, "Befaco MIDI Thing V2\n\nOutput 0\n  Tx bytes     : 0\n"); err != nil {
			errCh <- err
			return
		}
		// Create /dev/snd node last so polling sees complete /proc/asound metadata.
		errCh <- fs.addDevNode("midiC2D0")
	}()

	start := time.Now()
	got, err := p.WaitForUSBMIDIOut(context.Background())
	elapsed := time.Since(start)

	if writeErr := <-errCh; writeErr != nil {
		t.Fatalf("delayed device setup failed: %v", writeErr)
	}
	if err != nil {
		t.Fatalf("WaitForUSBMIDIOut() unexpected error: %v", err)
	}
	if !strings.Contains(got, "midiC2D0") {
		t.Errorf("WaitForUSBMIDIOut() = %q, want substring %q", got, "midiC2D0")
	}
	if elapsed < 20*time.Millisecond {
		t.Errorf("WaitForUSBMIDIOut() returned too fast (%v), expected delayed polling", elapsed)
	}
}

func TestWaitForUSBMIDIOut_RejectsNonUSBAndInputOnly(t *testing.T) {
	tests := []struct {
		name  string
		setup func(t *testing.T, fs *fakeALSA)
	}{
		{
			name: "non-USB MIDI card missing usbid",
			setup: func(t *testing.T, fs *fakeALSA) {
				fs.mustAddCardDir(t, 0, "VIRMIDI", false, "")
				fs.mustAddMIDIInfo(t, 0, 0, "Virtual Raw MIDI\n\nOutput 0\n  Tx bytes     : 0\n")
				fs.mustAddDevNode(t, "midiC0D0")
			},
		},
		{
			name: "input-only USB MIDI card without Output line",
			setup: func(t *testing.T, fs *fakeALSA) {
				fs.mustAddCardDir(t, 1, "KEYSTEP", true, "1c75:028a")
				fs.mustAddMIDIInfo(t, 1, 0, "Arturia KeyStep\n\nInput 0\n  Rx bytes     : 0\n")
				fs.mustAddDevNode(t, "midiC1D0")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fs := newFakeALSA(t)
			tc.setup(t, fs)

			p := fs.probe("", "", 10*time.Millisecond, 60*time.Millisecond)
			if dev, ok := p.HasUSBMIDIOut(); ok {
				t.Fatalf("HasUSBMIDIOut() = (%q, true), want false", dev)
			}

			_, err := p.WaitForUSBMIDIOut(context.Background())
			if err == nil {
				t.Fatalf("WaitForUSBMIDIOut() = nil error, want timeout error")
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("WaitForUSBMIDIOut() err = %v, want wrapping context.DeadlineExceeded", err)
			}
		})
	}
}

func TestWaitForUSBMIDIOut_DeviceFilter(t *testing.T) {
	t.Run("match via card id case-insensitively", func(t *testing.T) {
		fs := newFakeALSA(t)
		fs.mustAddCardDir(t, 0, "OTHER", true, "0001:0001")
		fs.mustAddMIDIInfo(t, 0, 0, "Other Synth\n\nOutput 0\n")
		fs.mustAddDevNode(t, "midiC0D0")

		fs.mustAddCardDir(t, 1, "MIDITHING", true, "cafe:0002")
		fs.mustAddMIDIInfo(t, 1, 0, "MIDI Device\n\nOutput 0\n")
		fs.mustAddDevNode(t, "midiC1D0")

		p := fs.probe("midithing", "", 10*time.Millisecond, 100*time.Millisecond)
		got, err := p.WaitForUSBMIDIOut(context.Background())
		if err != nil {
			t.Fatalf("WaitForUSBMIDIOut() unexpected error: %v", err)
		}
		if !strings.Contains(got, "midiC1D0") {
			t.Errorf("WaitForUSBMIDIOut() = %q, want substring %q", got, "midiC1D0")
		}
	})

	t.Run("match via /proc/asound/cards section scoped to card index", func(t *testing.T) {
		fs := newFakeALSA(t)
		fs.mustSetCardsFile(t,
			" 0 [PCH            ]: HDA-Intel - HDA Intel PCH\n"+
				"                      HDA Intel PCH at 0xdf240000 irq 130\n"+
				" 1 [MIDITHING      ]: USB-Audio - Befaco MIDI Thing V2\n"+
				"                      Befaco MIDI Thing V2 at usb-0000:00:14.0-1, full speed\n",
		)
		fs.mustAddCardDir(t, 1, "CARDONE", true, "cafe:0002")
		fs.mustAddMIDIInfo(t, 1, 0, "USB RawMIDI\n\nOutput 0\n")
		fs.mustAddDevNode(t, "midiC1D0")

		// Matches card 1's section in /proc/asound/cards.
		pMatch := fs.probe("befaco midi thing", "", 10*time.Millisecond, 100*time.Millisecond)
		got, err := pMatch.WaitForUSBMIDIOut(context.Background())
		if err != nil {
			t.Fatalf("WaitForUSBMIDIOut() unexpected error: %v", err)
		}
		if !strings.Contains(got, "midiC1D0") {
			t.Errorf("WaitForUSBMIDIOut() = %q, want substring %q", got, "midiC1D0")
		}

		// Filter matching card 0 MUST NOT falsely match card 1.
		pNoCrossMatch := fs.probe("hda intel pch", "", 10*time.Millisecond, 60*time.Millisecond)
		if _, err := pNoCrossMatch.WaitForUSBMIDIOut(context.Background()); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected timeout when filter matches a different card, got err = %v", err)
		}
	})

	t.Run("match via midi file header", func(t *testing.T) {
		fs := newFakeALSA(t)
		fs.mustAddCardDir(t, 3, "USBCARD", true, "cafe:0003")
		fs.mustAddMIDIInfo(t, 3, 0, "Befaco MIDI Thing V2\n\nOutput 0\n  Tx bytes     : 0\n")
		fs.mustAddDevNode(t, "midiC3D0")

		p := fs.probe("midi thing v2", "", 10*time.Millisecond, 100*time.Millisecond)
		got, err := p.WaitForUSBMIDIOut(context.Background())
		if err != nil {
			t.Fatalf("WaitForUSBMIDIOut() unexpected error: %v", err)
		}
		if !strings.Contains(got, "midiC3D0") {
			t.Errorf("WaitForUSBMIDIOut() = %q, want substring %q", got, "midiC3D0")
		}
	})

	t.Run("mismatch times out", func(t *testing.T) {
		fs := newFakeALSA(t)
		fs.mustAddCardDir(t, 1, "MIDITHING", true, "cafe:0002")
		fs.mustAddMIDIInfo(t, 1, 0, "Befaco MIDI Thing V2\n\nOutput 0\n")
		fs.mustAddDevNode(t, "midiC1D0")

		p := fs.probe("nonexistent", "", 10*time.Millisecond, 60*time.Millisecond)
		_, err := p.WaitForUSBMIDIOut(context.Background())
		if err == nil {
			t.Fatalf("WaitForUSBMIDIOut() = nil error, want timeout error")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("WaitForUSBMIDIOut() err = %v, want wrapping context.DeadlineExceeded", err)
		}
		if !strings.Contains(err.Error(), "nonexistent") {
			t.Errorf("WaitForUSBMIDIOut() err = %q, want filter name %q", err.Error(), "nonexistent")
		}
	})
}

func TestWaitForUSBMIDIOut_ContextCanceled(t *testing.T) {
	fs := newFakeALSA(t)
	p := fs.probe("", "", 20*time.Millisecond, 5*time.Second)

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(35 * time.Millisecond)
		cancel()
	}()

	_, err := p.WaitForUSBMIDIOut(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("WaitForUSBMIDIOut() err = %v, want wrapping context.Canceled", err)
	}
}

func TestCheckAudioInput(t *testing.T) {
	t.Run("capture device accepted", func(t *testing.T) {
		fs := newFakeALSA(t)
		fs.mustAddCardDir(t, 1, "Scarlett", true, "1235:8210")
		fs.mustAddDevNode(t, "pcmC1D0c")

		p := fs.probe("", "", 10*time.Millisecond, 100*time.Millisecond)
		got, err := p.CheckAudioInput(context.Background())
		if err != nil {
			t.Fatalf("CheckAudioInput() unexpected error: %v", err)
		}
		if !strings.Contains(got, "pcmC1D0c") {
			t.Errorf("CheckAudioInput() = %q, want substring %q", got, "pcmC1D0c")
		}
	})

	t.Run("playback-only rejected with detected cards", func(t *testing.T) {
		fs := newFakeALSA(t)
		fs.mustSetCardsFile(t,
			" 0 [PCH            ]: HDA-Intel - HDA Intel PCH\n"+
				"                      HDA Intel PCH at 0xdf240000 irq 130\n",
		)
		fs.mustAddCardDir(t, 0, "PCH", false, "")
		fs.mustAddDevNode(t, "pcmC0D0p")

		p := fs.probe("", "", 10*time.Millisecond, 100*time.Millisecond)
		_, err := p.CheckAudioInput(context.Background())
		if err == nil {
			t.Fatalf("CheckAudioInput() = nil error, want error for playback-only device")
		}
		if !strings.Contains(err.Error(), "PCH") {
			t.Errorf("CheckAudioInput() err = %q, want description containing detected card %q", err.Error(), "PCH")
		}
	})

	t.Run("no devices returns error", func(t *testing.T) {
		fs := newFakeALSA(t)
		p := fs.probe("", "", 10*time.Millisecond, 100*time.Millisecond)

		if _, err := p.CheckAudioInput(context.Background()); err == nil {
			t.Fatalf("CheckAudioInput() = nil error, want error when no devices exist")
		}
	})

	t.Run("AudioDeviceFilter match via card id", func(t *testing.T) {
		fs := newFakeALSA(t)
		fs.mustAddCardDir(t, 0, "PCH", false, "")
		fs.mustAddDevNode(t, "pcmC0D0c")
		fs.mustAddCardDir(t, 1, "Scarlett", true, "1235:8210")
		fs.mustAddDevNode(t, "pcmC1D0c")

		p := fs.probe("", "scarlett", 10*time.Millisecond, 100*time.Millisecond)
		got, err := p.CheckAudioInput(context.Background())
		if err != nil {
			t.Fatalf("CheckAudioInput() unexpected error: %v", err)
		}
		if !strings.Contains(got, "pcmC1D0c") {
			t.Errorf("CheckAudioInput() = %q, want substring %q", got, "pcmC1D0c")
		}
	})

	t.Run("AudioDeviceFilter match via /proc/asound/cards", func(t *testing.T) {
		fs := newFakeALSA(t)
		fs.mustSetCardsFile(t,
			" 0 [PCH            ]: HDA-Intel - HDA Intel PCH\n"+
				"                      HDA Intel PCH at 0xdf240000 irq 130\n"+
				" 1 [USB            ]: USB-Audio - Focusrite Scarlett 2i2\n"+
				"                      Focusrite Scarlett 2i2 at usb-0000:00:14.0-2, high speed\n",
		)
		fs.mustAddCardDir(t, 0, "PCH", false, "")
		fs.mustAddDevNode(t, "pcmC0D0c")
		fs.mustAddCardDir(t, 1, "USB", true, "1235:8210")
		fs.mustAddDevNode(t, "pcmC1D0c")

		p := fs.probe("", "scarlett", 10*time.Millisecond, 100*time.Millisecond)
		got, err := p.CheckAudioInput(context.Background())
		if err != nil {
			t.Fatalf("CheckAudioInput() unexpected error: %v", err)
		}
		if !strings.Contains(got, "pcmC1D0c") {
			t.Errorf("CheckAudioInput() = %q, want substring %q", got, "pcmC1D0c")
		}
	})

	t.Run("AudioDeviceFilter mismatch describes filter and detected card", func(t *testing.T) {
		fs := newFakeALSA(t)
		fs.mustAddCardDir(t, 0, "PCH", false, "")
		fs.mustAddDevNode(t, "pcmC0D0c")

		p := fs.probe("", "scarlett", 10*time.Millisecond, 100*time.Millisecond)
		_, err := p.CheckAudioInput(context.Background())
		if err == nil {
			t.Fatalf("CheckAudioInput() = nil error, want error for filter mismatch")
		}
		if !strings.Contains(err.Error(), "scarlett") {
			t.Errorf("CheckAudioInput() err = %q, want filter %q", err.Error(), "scarlett")
		}
		if !strings.Contains(err.Error(), "PCH") {
			t.Errorf("CheckAudioInput() err = %q, want detected card %q", err.Error(), "PCH")
		}
	})

	t.Run("context canceled", func(t *testing.T) {
		fs := newFakeALSA(t)
		p := fs.probe("", "", 10*time.Millisecond, 100*time.Millisecond)

		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := p.CheckAudioInput(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("CheckAudioInput() err = %v, want context.Canceled", err)
		}
	})
}
