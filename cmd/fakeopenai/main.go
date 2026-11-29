// Command fakeopenai serves a scripted OpenAI chat-completions endpoint, so
// zot and zot-ahp can be tried end to end with no API key and no network.
//
//	fakeopenai --addr 127.0.0.1:8899
//	OPENAI_API_KEY=x zot-ahp -- --provider openai --model gpt-4o-mini --base-url http://127.0.0.1:8899
//
// See package fakeopenai for which messages trigger which replies.
package main

import (
	"flag"
	"log"
	"net/http"
	"time"

	"github.com/dariopb/zot-ahp/internal/fakeopenai"
)

func main() {
	addr := flag.String("addr", "127.0.0.1:8899", "address to listen on")
	delay := flag.Duration("delay", 30*time.Millisecond, "pause between streamed chunks (0 for none)")
	quiet := flag.Bool("quiet", false, "don't log requests")
	flag.Parse()

	srv := &fakeopenai.Server{ChunkDelay: *delay}
	if !*quiet {
		srv.Logf = log.Printf
	}
	log.Printf("fake OpenAI listening on http://%s", *addr)
	log.Printf("try: OPENAI_API_KEY=x zot-ahp -- --provider openai --model gpt-4o-mini --base-url http://%s", *addr)
	log.Printf(`messages: "read <path>", "what's in the readme?", "run <command>", "slow", "fail", anything else echoes`)
	log.Fatal(http.ListenAndServe(*addr, srv))
}
