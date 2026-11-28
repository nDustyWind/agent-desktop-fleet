package agentbin

import (
	"bytes"
	"errors"
	"testing"
)

func TestBinaryIsALinuxExecutableWhenEmbedded(t *testing.T) {
	bin, err := Binary("x86_64")
	if errors.Is(err, ErrMissing) {
		t.Skip("built without the agent; run scripts/build-agent.sh")
	}
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(bin, []byte("\x7fELF")) {
		t.Fatal("the embedded amd64 agent is not an ELF executable")
	}
	if !Available() {
		t.Fatal("Available is false although an agent is embedded")
	}
}

func TestGoArch(t *testing.T) {
	for in, want := range map[string]string{"x86_64": "amd64", "aarch64": "arm64", "arm64": "arm64"} {
		if got, err := GoArch(in); err != nil || got != want {
			t.Fatalf("GoArch(%q) = %q, %v", in, got, err)
		}
	}
	if _, err := GoArch("riscv64"); err == nil {
		t.Fatal("riscv64 has no agent build")
	}
}
