package main

import "strings"

var appVersion = "0.3.1"
var appCommit = ""

func currentAppVersion() string { return strings.TrimSpace(appVersion) }
func currentAppCommit() string  { return strings.TrimSpace(appCommit) }
