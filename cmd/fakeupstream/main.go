// Command fakeupstream serves the scriptable Anthropic + OpenAI fake from
// internal/testupstream for e2e tests. Point SLUICE_ANTHROPIC_BASE_URL and
// SLUICE_OPENAI_BASE_URL at the printed URL. Control endpoints:
//
//	POST /_script   {"provider":"anthropic"|"openai","script":{...},"default":false}
//	GET  /_requests?provider=anthropic|openai
//	POST /_billing_session {"provider":"anthropic"|"openai","organization":"...","session":"...",
//	                        "balance_usd":12.5,"rotate":false,"challenge":false,"json_route":false}
//	POST /_reset
//
// Point SLUICE_BILLING_ANTHROPIC_ORIGIN and SLUICE_BILLING_OPENAI_ORIGIN at
// it too to read imported billing sessions from its fake billing consoles.
package main

import (
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"syscall"

	"github.com/BhavsarDheeraj/sluice/internal/testupstream"
)

func main() {
	host := flag.String("host", "127.0.0.1", "listen host")
	port := flag.Int("port", 8790, "listen port (0 = random)")
	lenient := flag.Bool("lenient", false, "skip request validation")
	flag.Parse()

	s, err := testupstream.Listen(fmt.Sprintf("%s:%d", *host, *port))
	if err != nil {
		log.Fatal(err)
	}
	s.SetLenient(*lenient)
	// e2e harnesses wait for this line.
	fmt.Printf("fakeupstream listening on %s\n", s.URL())

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	<-sig
	s.Close()
}
