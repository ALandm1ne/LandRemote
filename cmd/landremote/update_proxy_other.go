//go:build !windows

package main

import (
	"net/http"
	"net/url"
)

func systemUpdateProxy(*http.Request) (*url.URL, error) { return nil, nil }
