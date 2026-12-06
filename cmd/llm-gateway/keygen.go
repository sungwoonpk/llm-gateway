package main

import (
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"io"

	"github.com/sungwoonpk/llm-gateway/internal/gateway"
)

func keygenCmd(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("keygen", flag.ContinueOnError)
	fs.SetOutput(stderr)
	id := fs.String("id", "key-1", "name for the key in the configuration")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	var b [24]byte
	if _, err := rand.Read(b[:]); err != nil {
		fmt.Fprintln(stderr, "keygen:", err)
		return 1
	}
	key := "lgw-" + hex.EncodeToString(b[:])
	fmt.Fprintf(stdout, "API key (shown once, give it to the team): %s\n\n", key)
	fmt.Fprintf(stdout, "Put this under the team's \"keys\" in the configuration file:\n  {\"id\": %q, \"sha256\": %q}\n", *id, gateway.HashKey(key))
	return 0
}
