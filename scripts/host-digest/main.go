package main

import (
	"fmt"
	"os"

	"scenery.sh/internal/rustbuild"
)

func main() {
	digest, err := rustbuild.HostSourceDigest()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Println(digest)
}
