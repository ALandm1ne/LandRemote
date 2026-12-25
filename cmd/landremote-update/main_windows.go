package main

import (
	"os"

	"landremote/internal/winupdate"
)

func main() {
	if winupdate.RunHelper(os.Args[1:]) != nil {
		os.Exit(1)
	}
}
