package images

import (
	"bytes"
	"strings"
	"testing"
)

// A PULL SAYS ITS GENERATION BOOTS WITH THE KERNEL IT RECORDS (#1883), never that the node's
// kernel_image must be pointed at it: a launch takes a generation's recorded kernel in preference
// to the configuration, which is only the kernel of a generation recording none.
func TestAPullSaysItsGenerationBootsWithTheKernelItRecords(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	sayKernelPairing(&out, "ubuntu-2404-x64@g20261211032600", "/var/lib/billet/kernels/vmlinux-6.1.155-abc")

	said := out.String()

	for _, want := range []string{
		"ubuntu-2404-x64@g20261211032600 boots with the kernel it records as its pair, kept on this host at:\n\n" +
			"    /var/lib/billet/kernels/vmlinux-6.1.155-abc\n",
		"on another node once its own pull installs it, whatever node.firecracker.kernel_image",
		"only the kernel a generation recording none boots with",
		"`billet check` requires to be readable",
	} {
		if !strings.Contains(said, want) {
			t.Errorf("a pull said:\n%s\nwithout %q", said, want)
		}
	}

	if strings.Contains(said, "Point node.firecracker.kernel_image") {
		t.Errorf("a pull still tells the operator to point kernel_image at its kernel:\n%s", said)
	}
}
