// Command proofs is `openintern proofs` on its own. CI's bend job builds it
// from a cold cache, and without the rest of openintern (net/http, crypto/tls)
// that takes well under half the time.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/dnexdev/openintern/internal/proofgate"
)

func main() {
	if err := proofgate.Run(os.Args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			os.Exit(2)
		}
		fmt.Fprintf(os.Stderr, "proofs: %v\n", err)
		os.Exit(1)
	}
}
