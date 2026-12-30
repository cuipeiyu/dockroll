package docker

import (
	"encoding/binary"
	"strings"
	"testing"
)

func TestSplitRef(t *testing.T) {
	cases := []struct{ in, from, tag string }{
		{"nginx", "nginx", "latest"},
		{"nginx:1.27", "nginx", "1.27"},
		{"ghcr.io/foo/bar:v1", "ghcr.io/foo/bar", "v1"},
		{"registry:5000/foo/bar", "registry:5000/foo/bar", "latest"},
		{"repo@sha256:abc", "repo@sha256:abc", ""},
	}
	for _, c := range cases {
		from, tag := splitRef(c.in)
		if from != c.from || tag != c.tag {
			t.Fatalf("splitRef(%q) = (%q,%q), want (%q,%q)", c.in, from, tag, c.from, c.tag)
		}
	}
}

func TestDemux(t *testing.T) {
	payload := []byte("nginx: configuration file /etc/nginx/nginx.conf test is successful\n")
	frame := make([]byte, 8+len(payload))
	frame[0] = 1
	binary.BigEndian.PutUint32(frame[4:8], uint32(len(payload)))
	copy(frame[8:], payload)
	if got := demux(frame); got != string(payload) {
		t.Fatalf("demux = %q", got)
	}
}

func TestWithHostOverridesDockerHost(t *testing.T) {
	t.Setenv("DOCKER_HOST", "unix:///wrong.sock")
	c, err := New("unix:///Users/me/.docker/run/docker.sock")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, kv := range c.WithHost() {
		if strings.HasPrefix(kv, "DOCKER_HOST=") {
			got = append(got, kv)
		}
	}
	if len(got) != 1 || got[0] != "DOCKER_HOST=unix:///Users/me/.docker/run/docker.sock" {
		t.Fatalf("DOCKER_HOST entries = %v", got)
	}
}
