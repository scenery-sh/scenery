package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"scenery.sh/internal/rustbuild"
)

func main() {
	build := flag.Bool("build", false, "Resolve or build the embedded kernel and print its path instead of its source digest")
	flag.Parse()
	var value string
	var err error
	if *build {
		value, err = rustbuild.Host(context.Background())
	} else {
		value, err = rustbuild.HostSourceDigest()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(value)
}
