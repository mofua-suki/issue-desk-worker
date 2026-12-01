package hostload

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// readDRMGPU reads AMD's utilization and dedicated VRAM counters when exposed.
func readDRMGPU(root string) ([]byte, error) {
	cards, err := filepath.Glob(filepath.Join(root, "card[0-9]*"))
	if err != nil {
		return nil, err
	}
	for _, card := range cards {
		// Connector names also match the glob; only card numbers are devices.
		if _, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(card), "card")); err != nil {
			continue
		}
		device := filepath.Join(card, "device")
		vendor, err := os.ReadFile(filepath.Join(device, "vendor"))
		if err != nil || strings.TrimSpace(string(vendor)) != "0x1002" {
			continue
		}
		busy, err := os.ReadFile(filepath.Join(device, "gpu_busy_percent"))
		if err != nil {
			continue
		}
		utilization := strings.TrimSpace(string(busy))
		if len(parseGPU([]byte(utilization+", N/A"))) == 0 {
			continue
		}
		free := "N/A"
		totalRaw, e1 := os.ReadFile(filepath.Join(device, "mem_info_vram_total"))
		usedRaw, e2 := os.ReadFile(filepath.Join(device, "mem_info_vram_used"))
		total, e3 := strconv.ParseUint(strings.TrimSpace(string(totalRaw)), 10, 64)
		used, e4 := strconv.ParseUint(strings.TrimSpace(string(usedRaw)), 10, 64)
		if e1 == nil && e2 == nil && e3 == nil && e4 == nil && total > 0 && used <= total {
			free = strconv.FormatFloat(float64(total-used)/(1024*1024), 'f', -1, 64)
		}
		return []byte(fmt.Sprintf("%s, %s", utilization, free)), nil
	}
	return nil, errors.New("GPU counters unavailable")
}

// intelGPUSampler keeps one card's last valid RC6 counter and read time.
type intelGPUSampler struct {
	card  string
	value uint64
	at    time.Time
}

func (s *intelGPUSampler) read(root string, now time.Time) ([]byte, error) {
	cards, err := filepath.Glob(filepath.Join(root, "card[0-9]*"))
	if err != nil {
		return nil, err
	}
	for _, card := range cards {
		if _, err := strconv.Atoi(strings.TrimPrefix(filepath.Base(card), "card")); err != nil {
			continue
		}
		device := filepath.Join(card, "device")
		vendor, err := os.ReadFile(filepath.Join(device, "vendor"))
		if err != nil || strings.TrimSpace(string(vendor)) != "0x8086" {
			continue
		}
		driver, err := os.Readlink(filepath.Join(device, "driver"))
		if err != nil || filepath.Base(driver) != "i915" {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(card, "gt", "gt0", "rc6_residency_ms"))
		if err != nil {
			continue
		}
		value, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
		if err != nil {
			continue
		}
		previous, at, same := s.value, s.at, s.card == card
		s.card, s.value, s.at = card, value, now
		elapsed := now.Sub(at).Seconds() * 1000
		if !same || at.IsZero() || value < previous || elapsed <= 0 {
			return nil, errors.New("rc6 baseline unavailable")
		}
		percent := 100 * (1 - float64(value-previous)/elapsed)
		if percent < 0 {
			percent = 0
		}
		if percent > 100 {
			percent = 100
		}
		return []byte(strconv.FormatFloat(percent, 'f', -1, 64) + ", N/A"), nil
	}
	s.card, s.at = "", time.Time{}
	return nil, errors.New("intel GPU counters unavailable")
}
