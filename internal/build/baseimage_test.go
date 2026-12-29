package build

import (
	"slices"
	"testing"
)

func TestParseRef(t *testing.T) {
	for in, want := range map[string]imageRef{
		"node":                             {"registry-1.docker.io", "library/node", "latest"},
		"node:24.11-alpine3.22@sha256:abc": {"registry-1.docker.io", "library/node", "sha256:abc"},
		"node@sha256:abc":                  {"registry-1.docker.io", "library/node", "sha256:abc"},
		"docker.io/me/app:2":               {"registry-1.docker.io", "me/app", "2"},
		"localhost:5000/me/app":            {"localhost:5000", "me/app", "latest"},
		"registry.zyphron.example:5000/a:1@sha256:b": {"registry.zyphron.example:5000", "a", "sha256:b"},
	} {
		if got := parseRef(in); got != want {
			t.Errorf("%s: %+v, want %+v", in, got, want)
		}
	}
}

// Only instructions name base images: not a line of a heredoc or of a
// continued RUN that happens to start with "from".
func TestBaseImages(t *testing.T) {
	df := `ARG TAG=1
FROM --platform=linux/amd64 golang:1.27 AS build
RUN psql -c "select 1 \
  from users"
COPY <<EOF /app.py
from flask import Flask
EOF
FROM build AS test
FROM private/${TAG}
from alpine:3.22
FROM scratch
`
	if got := baseImages([]byte(df)); !slices.Equal(got, []string{"golang:1.27", "alpine:3.22"}) {
		t.Fatalf("%q", got)
	}
}

func TestExposedPort(t *testing.T) {
	for df, want := range map[string]int{
		"FROM a\nEXPOSE 80": 80,
		"FROM node AS dev\nEXPOSE 5173\nFROM nginx\nEXPOSE 8080/tcp":    8080,
		"FROM node AS base\nEXPOSE 3000\nFROM base AS build\nFROM base": 3000, // inherited
		"FROM node AS base\nEXPOSE 3000\nFROM base\nEXPOSE 4000 5000":   4000,
		"FROM node AS build\nEXPOSE 3000\nFROM node:slim":               3000, // a guess
		"FROM a\nEXPOSE 53/udp 8000-8010":                               8000,
		"FROM a\nEXPOSE $PORT":                                          0,
		"FROM a":                                                        0,
	} {
		if got := exposedPort([]byte(df)); got != want {
			t.Errorf("%q: %d, want %d", df, got, want)
		}
	}
}
