package eurorack

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	// DefaultDevSndDir is the default Linux ALSA device node directory.
	DefaultDevSndDir = "/dev/snd"
	// DefaultProcAsoundDir is the default Linux ALSA procfs metadata directory.
	DefaultProcAsoundDir = "/proc/asound"
	// DefaultPollInterval is the default delay between USB MIDI readiness polls.
	DefaultPollInterval = 2 * time.Second
	// DefaultTimeout is the default maximum wait for USB MIDI output enumeration.
	DefaultTimeout = 60 * time.Second
)

var (
	midiDevRe         = regexp.MustCompile(`^midiC(\d+)D\d+$`)
	pcmCaptureRe      = regexp.MustCompile(`^pcmC(\d+)D\d+c$`)
	procCardsHeaderRe = regexp.MustCompile(`^\s*(\d+)\s+\[`)
)

// HardwareProbe checks host ALSA USB MIDI output readiness and audio capture availability.
type HardwareProbe interface {
	WaitForUSBMIDIOut(ctx context.Context) (string, error)
	CheckAudioInput(ctx context.Context) (string, error)
}

// ALSAProbe inspects Linux /dev/snd and /proc/asound trees using pure Go.
type ALSAProbe struct {
	DevSndDir         string
	ProcAsoundDir     string
	MIDIDeviceFilter  string
	AudioDeviceFilter string
	PollInterval      time.Duration
	Timeout           time.Duration
}

var _ HardwareProbe = (*ALSAProbe)(nil)

func (p *ALSAProbe) devSndDir() string {
	if p.DevSndDir == "" {
		return DefaultDevSndDir
	}
	return p.DevSndDir
}

func (p *ALSAProbe) procAsoundDir() string {
	if p.ProcAsoundDir == "" {
		return DefaultProcAsoundDir
	}
	return p.ProcAsoundDir
}

func (p *ALSAProbe) pollInterval() time.Duration {
	if p.PollInterval <= 0 {
		return DefaultPollInterval
	}
	return p.PollInterval
}

func (p *ALSAProbe) timeout() time.Duration {
	if p.Timeout <= 0 {
		return DefaultTimeout
	}
	return p.Timeout
}

// HasUSBMIDIOut checks immediately whether a matching USB ALSA MIDI output device exists.
func (p *ALSAProbe) HasUSBMIDIOut() (string, bool) {
	devDir := p.devSndDir()
	procDir := p.procAsoundDir()

	matches, err := filepath.Glob(filepath.Join(devDir, "midiC*D*"))
	if err != nil {
		return "", false
	}
	sort.Strings(matches)

	cardsMap := readProcCardsByIndex(procDir)

	for _, path := range matches {
		m := midiDevRe.FindStringSubmatch(filepath.Base(path))
		if len(m) != 2 {
			continue
		}
		cardIdx := m[1]
		if !isUSBCard(procDir, cardIdx) {
			continue
		}

		cardID := readCardID(procDir, cardIdx)
		cardsEntry := cardsMap[cardIdx]

		midiInfoPaths, err := filepath.Glob(filepath.Join(procDir, "card"+cardIdx, "midi*"))
		if err != nil {
			continue
		}
		sort.Strings(midiInfoPaths)

		for _, midiInfoPath := range midiInfoPaths {
			info, err := os.Stat(midiInfoPath)
			if err != nil || info.IsDir() {
				continue
			}

			header, hasOutput := parseMIDIFile(midiInfoPath)
			if !hasOutput {
				continue
			}

			if matchesFilter(p.MIDIDeviceFilter, cardID, cardsEntry, header) {
				label := header
				if label == "" {
					label = cardID
				}
				if label != "" {
					return fmt.Sprintf("%s (card %s: %s)", path, cardIdx, label), true
				}
				return fmt.Sprintf("%s (card %s)", path, cardIdx), true
			}
		}
	}

	return "", false
}

// WaitForUSBMIDIOut checks immediately for a matching USB MIDI output device,
// then polls every PollInterval until found, Timeout elapses, or ctx is cancelled.
func (p *ALSAProbe) WaitForUSBMIDIOut(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if dev, ok := p.HasUSBMIDIOut(); ok {
		return dev, nil
	}

	timeout := p.timeout()
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ticker := time.NewTicker(p.pollInterval())
	defer ticker.Stop()

	for {
		select {
		case <-waitCtx.Done():
			if ctx.Err() != nil {
				return "", fmt.Errorf("waiting for USB MIDI output cancelled: %w", ctx.Err())
			}
			filterDesc := ""
			if p.MIDIDeviceFilter != "" {
				filterDesc = fmt.Sprintf(" matching %q", p.MIDIDeviceFilter)
			}
			return "", fmt.Errorf("timed out after %s waiting for USB MIDI output%s (%s): %w", timeout, filterDesc, p.describeMIDICards(), context.DeadlineExceeded)
		case <-ticker.C:
			if dev, ok := p.HasUSBMIDIOut(); ok {
				return dev, nil
			}
		}
	}
}

// CheckAudioInput verifies that a matching ALSA audio capture device (pcmC*D*c) exists.
func (p *ALSAProbe) CheckAudioInput(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}

	devDir := p.devSndDir()
	procDir := p.procAsoundDir()

	matches, err := filepath.Glob(filepath.Join(devDir, "pcmC*D*c"))
	if err != nil {
		return "", fmt.Errorf("failed to scan ALSA capture devices in %s: %w", devDir, err)
	}
	sort.Strings(matches)

	cardsMap := readProcCardsByIndex(procDir)
	var seenCapture []string

	for _, path := range matches {
		base := filepath.Base(path)
		m := pcmCaptureRe.FindStringSubmatch(base)
		if len(m) != 2 {
			continue
		}
		cardIdx := m[1]
		cardID := readCardID(procDir, cardIdx)
		cardsEntry := cardsMap[cardIdx]

		if cardID != "" {
			seenCapture = append(seenCapture, fmt.Sprintf("%s (card %s: %s)", base, cardIdx, cardID))
		} else {
			seenCapture = append(seenCapture, fmt.Sprintf("%s (card %s)", base, cardIdx))
		}

		if matchesFilter(p.AudioDeviceFilter, cardID, cardsEntry) {
			if cardID != "" {
				return fmt.Sprintf("%s (card %s: %s)", path, cardIdx, cardID), nil
			}
			return fmt.Sprintf("%s (card %s)", path, cardIdx), nil
		}
	}

	filterDesc := ""
	if p.AudioDeviceFilter != "" {
		filterDesc = fmt.Sprintf(" matching %q", p.AudioDeviceFilter)
	}
	cardsDesc := p.describeAudioCards(cardsMap, seenCapture)
	return "", fmt.Errorf("no ALSA audio capture device found%s (%s)", filterDesc, cardsDesc)
}

func (p *ALSAProbe) describeMIDICards() string {
	devDir := p.devSndDir()
	procDir := p.procAsoundDir()

	matches, err := filepath.Glob(filepath.Join(devDir, "midiC*D*"))
	if err != nil || len(matches) == 0 {
		return "no /dev/snd/midiC*D* devices detected"
	}
	sort.Strings(matches)

	var descs []string
	for _, path := range matches {
		base := filepath.Base(path)
		m := midiDevRe.FindStringSubmatch(base)
		if len(m) != 2 {
			continue
		}
		cardIdx := m[1]
		cardID := readCardID(procDir, cardIdx)
		if cardID == "" {
			cardID = "unknown"
		}
		var reasons []string
		if !isUSBCard(procDir, cardIdx) {
			reasons = append(reasons, "non-USB")
		}
		hasOut := false
		midiInfoPaths, _ := filepath.Glob(filepath.Join(procDir, "card"+cardIdx, "midi*"))
		for _, midiInfoPath := range midiInfoPaths {
			info, statErr := os.Stat(midiInfoPath)
			if statErr != nil || info.IsDir() {
				continue
			}
			if _, ok := parseMIDIFile(midiInfoPath); ok {
				hasOut = true
				break
			}
		}
		if !hasOut {
			reasons = append(reasons, "no Output port")
		}
		if len(reasons) > 0 {
			descs = append(descs, fmt.Sprintf("%s [card %s %s: %s]", base, cardIdx, cardID, strings.Join(reasons, ", ")))
		} else {
			descs = append(descs, fmt.Sprintf("%s [card %s %s]", base, cardIdx, cardID))
		}
	}

	if len(descs) == 0 {
		return "no /dev/snd/midiC*D* devices detected"
	}
	return "detected MIDI devices: " + strings.Join(descs, "; ")
}

func (p *ALSAProbe) describeAudioCards(cardsMap map[string]string, seenCapture []string) string {
	var parts []string
	if len(seenCapture) > 0 {
		parts = append(parts, "capture devices: "+strings.Join(seenCapture, "; "))
	} else {
		parts = append(parts, "capture devices: none")
	}

	cardSummary := summarizeCards(p.procAsoundDir(), cardsMap)
	if cardSummary != "" {
		parts = append(parts, "detected cards: "+cardSummary)
	} else {
		parts = append(parts, "detected cards: none")
	}

	return strings.Join(parts, "; ")
}

func summarizeCards(procDir string, cardsMap map[string]string) string {
	seen := make(map[string]string)
	for idx, entry := range cardsMap {
		firstLine := strings.TrimSpace(strings.SplitN(entry, "\n", 2)[0])
		if firstLine != "" {
			seen[idx] = firstLine
		}
	}

	cardDirs, err := filepath.Glob(filepath.Join(procDir, "card*"))
	if err == nil {
		for _, dir := range cardDirs {
			info, statErr := os.Stat(dir)
			if statErr != nil || !info.IsDir() {
				continue
			}
			base := filepath.Base(dir)
			idx := strings.TrimPrefix(base, "card")
			if idx == "" {
				continue
			}
			if _, exists := seen[idx]; !exists {
				if id := readCardID(procDir, idx); id != "" {
					seen[idx] = fmt.Sprintf("%s [%s]", idx, id)
				} else {
					seen[idx] = idx
				}
			}
		}
	}

	if len(seen) == 0 {
		return ""
	}

	keys := make([]string, 0, len(seen))
	for k := range seen {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, seen[k])
	}
	return strings.Join(out, ", ")
}

func isUSBCard(procDir, cardIdx string) bool {
	info, err := os.Stat(filepath.Join(procDir, "card"+cardIdx, "usbid"))
	return err == nil && !info.IsDir()
}

func readCardID(procDir, cardIdx string) string {
	data, err := os.ReadFile(filepath.Join(procDir, "card"+cardIdx, "id"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func readProcCardsByIndex(procDir string) map[string]string {
	result := make(map[string]string)
	data, err := os.ReadFile(filepath.Join(procDir, "cards"))
	if err != nil {
		return result
	}

	var currentIdx string
	var currentLines []string
	flush := func() {
		if currentIdx != "" {
			result[currentIdx] = strings.Join(currentLines, "\n")
		}
	}

	for _, line := range strings.Split(string(data), "\n") {
		if m := procCardsHeaderRe.FindStringSubmatch(line); len(m) == 2 {
			flush()
			currentIdx = m[1]
			currentLines = []string{line}
			continue
		}
		if currentIdx != "" && strings.TrimSpace(line) != "" {
			currentLines = append(currentLines, line)
		}
	}
	flush()

	return result
}

func parseMIDIFile(path string) (header string, hasOutput bool) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}

	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "Output ") {
			hasOutput = true
			continue
		}
		if strings.HasPrefix(trimmed, "Input ") {
			continue
		}
		if header == "" {
			header = trimmed
		}
	}
	return header, hasOutput
}

func matchesFilter(filter string, candidates ...string) bool {
	if filter == "" {
		return true
	}
	needle := strings.ToLower(filter)
	for _, c := range candidates {
		if c != "" && strings.Contains(strings.ToLower(c), needle) {
			return true
		}
	}
	return false
}
