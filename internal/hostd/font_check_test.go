package hostd

import (
	"os/exec"
	"testing"
)

func TestChromiumJapaneseFontCheck(t *testing.T) {
	cmd := exec.Command("node", "--test", "--test-name-pattern=^ChromiumCheckRequiresJapaneseFonts$", "../../deploy/tools-policy.test.mts")
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Chromium font check: %v\n%s", err, output)
	}
}
