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

	sayKernelPairing(&out, "/var/lib/billet/kernels/vmlinux-6.1.155-abc")

	said := out.String()

	for _, want := range []string{
		"It boots with the kernel it records as its pair, kept at:\n\n    /var/lib/billet/kernels/vmlinux-6.1.155-abc\n",
		"whatever node.firecracker.kernel_image names",
		"only the kernel a\ngeneration recording none boots with",
	} {
		if !strings.Contains(said, want) {
			t.Errorf("a pull said:\n%s\nwithout %q", said, want)
		}
	}

	if strings.Contains(said, "Point node.firecracker.kernel_image") {
		t.Errorf("a pull still tells the operator to point kernel_image at its kernel:\n%s", said)
	}
}
