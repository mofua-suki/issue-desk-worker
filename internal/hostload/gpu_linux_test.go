package hostload

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func intelFixture(t *testing.T, vendor, counter string) (string, string) {
	t.Helper()
	root := t.TempDir()
	device := filepath.Join(root, "card0", "device")
	gt := filepath.Join(root, "card0", "gt", "gt0")
	for _, dir := range []string{device, gt} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(device, "vendor"), []byte(vendor), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/sys/bus/pci/drivers/i915", filepath.Join(device, "driver")); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(gt, "rc6_residency_ms")
	if counter != "" {
		if err := os.WriteFile(path, []byte(counter), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return root, path
}

func TestIntelRC6Percent(t *testing.T) {
	root, path := intelFixture(t, "0x8086", "1000")
	sampler := &intelGPUSampler{}
	now := time.Unix(100, 0)
	f := newFixture()
	f.meter.gpu.read = func(context.Context) ([]byte, error) { return sampler.read(root, now) }
	first := f.meter.Measure(f.at)
	if _, ok := first["gpuPercent"]; ok {
		t.Fatal(first)
	}
	if err := os.WriteFile(path, []byte("1500"), 0600); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Second)
	load := f.meter.Measure(f.at)
	if load["gpuPercent"] != 75 {
		t.Fatal(load)
	}
	if _, ok := load["freeVramMB"]; ok {
		t.Fatal(load)
	}
}

func TestIntelRC6Omitted(t *testing.T) {
	for _, name := range []string{"first", "decreased", "missing", "invalid", "other vendor"} {
		t.Run(name, func(t *testing.T) {
			vendor, counter := "0x8086", "1000"
			if name == "missing" {
				counter = ""
			}
			if name == "invalid" {
				counter = "bad"
			}
			if name == "other vendor" {
				vendor = "0x1002"
			}
			root, path := intelFixture(t, vendor, counter)
			sampler := &intelGPUSampler{}
			now := time.Unix(100, 0)
			f := newFixture()
			f.meter.gpu.read = func(context.Context) ([]byte, error) { return sampler.read(root, now) }
			if name == "decreased" {
				f.meter.Measure(f.at)
				if err := os.WriteFile(path, []byte("500"), 0600); err != nil {
					t.Fatal(err)
				}
				now = now.Add(2 * time.Second)
			}
			load := f.meter.Measure(f.at)
			if _, ok := load["gpuPercent"]; ok {
				t.Fatal(load)
			}
			if load["loadAverage1m"] != 1.5 || load["freeMemoryMB"] != 2048 {
				t.Fatal(load)
			}
		})
	}
}
