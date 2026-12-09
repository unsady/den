package main

import (
	"slices"
	"strings"
	"testing"
)

func TestRunArgs(t *testing.T) {
	c := hostConfig{Name: "den", Image: "den:latest", Volume: "den", Home: "/home/me/den", CPUs: 2, Memory: "1G", Env: map[string]string{"TZ": "America/New_York"}}

	apple := strings.Join(appleContainer.runArgs(c), " ")
	if want := "run -d --name den -c 2 -m 1G -v /home/me/den:/home/agent -v den:/var/lib/den -e TZ=America/New_York den:latest"; apple != want {
		t.Errorf("container:\n got %s\nwant %s", apple, want)
	}

	for _, e := range []engine{docker, podman} {
		args := e.runArgs(c)
		got := strings.Join(args, " ")
		if want := "run -d --name den --cpus 2 -m 1G --restart unless-stopped --security-opt no-new-privileges --pids-limit 512 -v /home/me/den:/home/agent -v den:/var/lib/den -e TZ=America/New_York den:latest"; got != want {
			t.Errorf("%s:\n got %s\nwant %s", e, got, want)
		}
		if slices.Contains(args, "-c") {
			t.Errorf("%s takes --cpus, not -c", e)
		}
	}

	// den joins a network of its own once it has one.
	c.Network = "den"
	for _, e := range []engine{appleContainer, docker, podman} {
		if got := strings.Join(e.runArgs(c), " "); !strings.HasPrefix(got, "run -d --name den --network den ") {
			t.Errorf("%s network: %s", e, got)
		}
	}
	c.Network = ""

	// The app's port is published only on the address den app pair chose.
	c.App = "100.69.1.2"
	if got := strings.Join(appleContainer.runArgs(c), " "); !strings.Contains(got, " -p 100.69.1.2:4400:4400 ") {
		t.Errorf("published: %s", got)
	}
	c.App = "fd7a::1"
	if got := strings.Join(docker.runArgs(c), " "); !strings.Contains(got, " -p [fd7a::1]:4400:4400 ") {
		t.Errorf("published on IPv6: %s", got)
	}

	// The backups folder is mounted only once backups are set up.
	if got := strings.Join(docker.runArgs(c), " "); strings.Contains(got, "backups") {
		t.Errorf("a backups folder without backups: %s", got)
	}
	c.Backups = "/home/me/backups"
	if got := strings.Join(docker.runArgs(c), " "); !strings.Contains(got, " -v /home/me/backups:/var/backups/den -e DEN_BACKUPS=/var/backups/den ") {
		t.Errorf("backups: %s", got)
	}
}

func TestPickEngine(t *testing.T) {
	if got := pickEngine("podman"); got != podman {
		t.Errorf("a saved runtime wins, got %s", got)
	}
}

func TestPrevious(t *testing.T) {
	cases := map[string]string{
		"den:latest":                       "den:previous",
		"den":                              "den:previous",
		"ghcr.io/unsady/den:v0.4.0":        "ghcr.io/unsady/den:previous",
		"localhost:5000/den":               "localhost:5000/den:previous",
		"den:previous":                     "",
		"ghcr.io/unsady/den@sha256:04a0a9": "",
	}
	for image, want := range cases {
		if got := previous(image); got != want {
			t.Errorf("previous(%q) = %q, want %q", image, got, want)
		}
	}
}

func TestRunning(t *testing.T) {
	cases := []struct {
		e       engine
		inspect string
		want    bool
	}{
		{appleContainer, `[{"configuration":{"id":"den","labels":{"note":"running"}},"status":{"state":"running"}}]`, true},
		{appleContainer, `[{"configuration":{"id":"den","labels":{"note":"running"}},"status":{"state":"stopped"}}]`, false},
		{appleContainer, `[{"configuration":{"id":"den"},"status":"running"}]`, true},
		{appleContainer, `[{"configuration":{"id":"den"},"status":"stopped"}]`, false},
		{docker, `[{"Id":"x","State":{"Status":"running","Running":true}}]`, true},
		{docker, `[{"Id":"x","State":{"Status":"exited","Running":false},"Config":{"Env":["NOTE=\"running\""]}}]`, false},
		{podman, `[{"State":{"Status":"running","Running":true}}]`, true},
		{docker, `[{"State":{"Status":"paused","Running":true,"Paused":true}}]`, false},
		{docker, `not json`, false},
		{docker, `[]`, false},
	}
	for _, tc := range cases {
		if got := tc.e.running([]byte(tc.inspect)); got != tc.want {
			t.Errorf("%s %s: %v, want %v", tc.e, tc.inspect, got, tc.want)
		}
	}
}
