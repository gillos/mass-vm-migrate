// svmotion migrates VMs between two clusters of one vCenter, several at a time.
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"log"
	"net/url"
	"os"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/vmware/govmomi/vim25/soap"
	"golang.org/x/term"
)

func main() {
	os.Exit(run())
}

func run() int {
	fail := func(err error) int {
		fmt.Fprintln(os.Stderr, "svmotion:", err)
		return 1
	}
	insecureEnv := os.Getenv("GOVC_INSECURE") == "1" || os.Getenv("GOVC_INSECURE") == "true"
	host := flag.String("url", os.Getenv("GOVC_URL"), "vCenter host or URL (env GOVC_URL)")
	user := flag.String("user", os.Getenv("GOVC_USERNAME"), "user name (env GOVC_USERNAME)")
	insecure := flag.Bool("insecure", insecureEnv, "skip TLS certificate verification (env GOVC_INSECURE)")
	ca := flag.String("ca", "", "PEM file with the CA that signed the vCenter certificate")
	parallel := flag.Int("parallel", 4, "migrations to run at the same time (1-32)")
	logPath := flag.String("log", "svmotion.log", "log file, appended to")
	flag.Usage = func() {
		fmt.Fprintln(flag.CommandLine.Output(), "Usage: svmotion -url vcenter.example.com -user name@domain [flags]\n\n"+
			"The password is read from GOVC_PASSWORD, or prompted for.")
		flag.PrintDefaults()
	}
	flag.Parse()
	if *parallel < 1 || *parallel > maxParallel {
		return fail(fmt.Errorf("-parallel must be between 1 and %d", maxParallel))
	}

	in := bufio.NewReader(os.Stdin)
	ask := func(prompt string, v *string) {
		if *v == "" {
			fmt.Print(prompt)
			line, _ := in.ReadString('\n')
			*v = strings.TrimSpace(line)
		}
	}
	ask("vCenter: ", host)
	if *host == "" {
		return fail(fmt.Errorf("no vCenter given"))
	}
	u, err := soap.ParseURL(*host)
	if err != nil {
		return fail(err)
	}
	pw := os.Getenv("GOVC_PASSWORD")
	if u.User != nil {
		if *user == "" {
			*user = u.User.Username()
		}
		if p, ok := u.User.Password(); ok && pw == "" {
			pw = p
		}
	}
	ask("User: ", user)
	if pw == "" {
		fmt.Printf("Password for %s: ", *user)
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Println()
		if err != nil {
			return fail(err)
		}
		pw = string(b)
	}
	u.User = url.UserPassword(*user, pw)

	f, err := os.OpenFile(*logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return fail(err)
	}
	defer f.Close()
	log.SetOutput(f)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fmt.Printf("Connecting to %s...\n", u.Host)
	cctx, done := context.WithTimeout(ctx, time.Minute)
	c, err := connect(cctx, u, *insecure, *ca)
	done()
	if err != nil {
		return fail(err)
	}
	defer func() {
		lctx, done := context.WithTimeout(context.Background(), 10*time.Second)
		defer done()
		_ = c.Logout(lctx)
	}()

	m := newModel(ctx, c.Client, *parallel)
	if _, err := tea.NewProgram(m, tea.WithAltScreen()).Run(); err != nil {
		return fail(err)
	}
	return m.report(os.Stdout, *logPath)
}
