// Command justdownload-hf downloads from the Hugging Face Hub and keeps every
// byte it already got, so a broken download continues where it stopped.
package main

import (
	"fmt"
	"os"
)

// version is set by scripts/build.sh.
var version = "dev"

func main() {
	fmt.Fprintf(os.Stderr, "justdownload-hf %s: nothing here yet\n", version)
	os.Exit(1)
}
