package main

import (
	"log"
	"os"
	"path/filepath"
)

const (
	gatewayURL   = "https://10.43.0.50:8081"
	maxFileBytes = 256 << 20
	maxLogBytes  = 64 << 10

	tokenFile   = "var/run/secrets/sandbox-gateway/token" // #nosec G101 -- path of the projected token, not a credential
	caFile      = "var/run/secrets/sandbox-gateway/ca.crt"
	archiveFile = "input/job.tar"
	reportFile  = "result/report"
	projectDir  = "project"
	outputFile  = "output"
)

// pod is what the containers of one job share: the gateway and the volumes mounted under root.
type pod struct {
	gatewayURL string
	root       string
}

func (p pod) path(elements ...string) string {
	return filepath.Join(append([]string{p.root}, elements...)...)
}

func main() {
	log.SetPrefix("jobworker: ")
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)

	if len(os.Args) != 2 {
		usage()
	}
	job := pod{gatewayURL, "/"}
	status := 0
	var err error
	switch os.Args[1] {
	case "fetch":
		err = job.fetch()
	case "command":
		err = job.runCommand()
	case "publish":
		status, err = job.publish()
	default:
		usage()
	}
	if err != nil {
		log.Print(err)
		os.Exit(statusUnusable)
	}
	os.Exit(status)
}

func usage() {
	log.Print("usage: jobworker <fetch|command|publish>")
	os.Exit(2)
}
