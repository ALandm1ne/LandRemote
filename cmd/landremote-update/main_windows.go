package main

import (
	"os"

	"landremote/internal/winupdate"
)

func main() {
	if len(os.Args) == 4 && os.Args[1] == "--verify-b2" {
		if winupdate.VerifyB2Directory(os.Args[2], os.Args[3]) != nil {
			os.Exit(1)
		}
		return
	}
	if winupdate.RunHelper(os.Args[1:]) != nil {
		os.Exit(1)
	}
}
