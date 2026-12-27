package main

import "strings"

var appVersion = "0.2.3"
var appCommit = ""

func currentAppVersion() string { return strings.TrimSpace(appVersion) }
func currentAppCommit() string  { return strings.TrimSpace(appCommit) }
