package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/netip"
	"strings"

	"github.com/unsady/den/internal/app"
	"github.com/unsady/den/internal/config"
)

// appCommand runs den app in the container: token makes a token for one
// more device and prints it with the pin of den's certificate, and unpair
// forgets them all.
func appCommand(cfg config.Config, args []string) error {
	if err := admin(); err != nil {
		return err
	}
	if len(args) != 1 {
		return errors.New("app needs a subcommand: token or unpair")
	}
	switch args[0] {
	case "token":
		token, pin, err := app.Pair(cfg)
		if err != nil {
			return err
		}
		fmt.Println(token, pin)
		return nil
	case "unpair":
		return app.Unpair(cfg)
	}
	return fmt.Errorf("unknown app subcommand %q", args[0])
}

// hostApp runs den app on the host. pair publishes den's port for the app
// on one address of this machine and prints what one more device needs to
// connect; unpair takes the port and every device's token away.
func hostApp(c hostConfig, args []string) error {
	if len(args) == 0 {
		return errors.New("app needs a subcommand: pair or unpair")
	}
	switch args[0] {
	case "pair":
		fs := flag.NewFlagSet("app pair", flag.ContinueOnError)
		address := fs.String("address", "", "the address of this machine the app reaches den at: the one paired before, else 127.0.0.1")
		if err := fs.Parse(args[1:]); err != nil {
			return err
		}
		return pair(c, *address)
	case "unpair":
		if err := insideQuiet(c, "", "app", "unpair"); err != nil {
			return err
		}
		if c.App != "" {
			c.App = ""
			if err := c.save(); err != nil {
				return err
			}
			if err := launch(c, "Closing den's port for the app", recreate); err != nil {
				return err
			}
		}
		done("No app can reach den now")
		return nil
	}
	return fmt.Errorf("unknown app subcommand %q", args[0])
}

func pair(c hostConfig, address string) error {
	if address == "" {
		address = c.App
	}
	if address == "" {
		address = "127.0.0.1"
	}
	ip, err := netip.ParseAddr(address)
	if err != nil {
		return fmt.Errorf("%q is not an IP address", address)
	}
	if !local(ip) {
		return fmt.Errorf("%s is not an address of this machine", ip)
	}

	// The token comes first, so an old den in the container stops pair
	// before it moves the port.
	var fields []string
	err = step("Making the app's token", func(context.Context) error {
		out, err := c.engine().command("exec", c.Name, "den", "app", "token").Output()
		fields = strings.Fields(string(out))
		return err
	})
	if err != nil {
		return err
	}
	if len(fields) != 2 {
		return errors.New("den in the container is older than this den: run den update")
	}

	// The port is published only on that address, so den is not reachable
	// from every network the machine joins.
	if c.App != ip.String() {
		c.App = ip.String()
		if err := c.save(); err != nil {
			return err
		}
		if err := launch(c, "Opening den's port for the app", recreate); err != nil {
			return err
		}
	}

	link := fmt.Sprintf("den://%s@%s?pin=%s", fields[0], net.JoinHostPort(ip.String(), fmt.Sprint(app.Port)), fields[1])
	fmt.Printf("\nPaste this in the app's settings, under Server:\n\n%s\n\n", link)
	fmt.Println("It lets one device in until den app unpair; keep it to yourself. Run den app pair again for another device.")
	if ip.IsLoopback() {
		fmt.Println("Only this computer reaches den at this address; for a phone, pair with --address and an address it can reach.")
	}
	return nil
}

// local says whether ip is one of this machine's addresses.
func local(ip netip.Addr) bool {
	for _, own := range localAddrs() {
		if own == ip {
			return true
		}
	}
	return false
}

func localAddrs() []netip.Addr {
	addrs, _ := net.InterfaceAddrs()
	var list []netip.Addr
	for _, a := range addrs {
		if p, err := netip.ParsePrefix(a.String()); err == nil {
			list = append(list, p.Addr().Unmap())
		}
	}
	return list
}
