package main

import "github.com/dnexdev/openintern/internal/proofgate"

func init() {
	register("proofs", "Bend proof gate: proofs check|prove|build|mutants, proofs hook laws|post|stop", proofgate.Run)
}
