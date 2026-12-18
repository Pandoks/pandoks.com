package ardia_test

import (
	"e2e"
	"flag"
	"testing"
)

var ardiaImage = flag.String("ardia-image", "local-registry:5000/ardia:latest", "Ardia image to test")

func TestArdia(t *testing.T) {
	e2e.RunSuite(t, "Ardia e2e")
}
