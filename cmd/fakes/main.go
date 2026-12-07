// Command fakes runs fake Slack and fake T3 servers for local development:
// `task dev:fakes` in one terminal, `task dev:run` in another, then open the
// fake Slack's web UI at http://127.0.0.1:3790/ to talk to the bot, or use
//
//	curl -X POST localhost:3790/_fake/say \
//	  -d '{"channel":"C0HELP","user":"U0JANE","text":"@bot my pipeline fails"}'
//	curl localhost:3790/_fake/state
package main

import (
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"syscall"

	"app/fakes/slackfake"
	"app/fakes/t3fake"
)

func main() {
	slackAddr := flag.String("slack-addr", "127.0.0.1:3790", "fake Slack listen address")
	t3Addr := flag.String("t3-addr", "127.0.0.1:3791", "fake T3 listen address")
	token := flag.String("t3-token", "dev-token", "bearer token the fake T3 accepts")
	autoReply := flag.Bool("auto-reply", true, "answer every T3 send with an echo reply")
	withT3 := flag.Bool("t3", true, "run the fake T3; -t3=false runs fake Slack only, for use with a real T3")
	flag.Parse()

	slack, err := slackfake.New(slackfake.Options{Addr: *slackAddr})
	if err != nil {
		log.Fatal(err)
	}
	defer slack.Close()

	slack.SeedChannel("C0HELP", "platform-support")
	slack.SeedChannel("C0RANDOM", "random")
	slack.SeedUser(slackfake.User{ID: "U0JANE", Name: "jane", RealName: "Jane Doe", DisplayName: "Jane", Email: "jane@example.com", Title: "SRE", TZ: "Europe/Athens", Fields: map[string]string{"Team": "Platform Team"}})
	slack.SeedUser(slackfake.User{ID: "U0BOB", Name: "bob", RealName: "Bob Smith", DisplayName: "Bob", Email: "bob@example.com", Title: "Developer", TZ: "Europe/London"})

	log.Printf("fake Slack UI:  %s/ (API %s)", slack.URL, slack.APIURL())
	for _, url := range reachableURLs(*slackAddr) {
		log.Printf("fake Slack UI:  %s", url)
	}

	if *withT3 {
		t3, err := t3fake.New(t3fake.Options{Addr: *t3Addr, Token: *token, AutoReply: *autoReply})
		if err != nil {
			log.Fatal(err)
		}
		defer t3.Close()

		log.Printf("fake T3 MCP:    %s (token %q, auto-reply %v)", t3.MCPURL(), *token, *autoReply)
	}

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)
	<-stop
}

// reachableURLs lists the UI on each interface address when the fake listens
// on all interfaces (":3790" or "0.0.0.0:3790").
func reachableURLs(addr string) []string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || (host != "" && !net.ParseIP(host).IsUnspecified()) {
		return nil
	}

	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}

	var urls []string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagRunning == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := iface.Addrs()
		for _, a := range addrs {
			ip, _, err := net.ParseCIDR(a.String())
			if err != nil || ip.To4() == nil {
				continue
			}
			urls = append(urls, fmt.Sprintf("http://%s/ (%s)", net.JoinHostPort(ip.String(), port), iface.Name))
		}
	}

	return urls
}
