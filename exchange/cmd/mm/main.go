// Command mm will run the market maker as a separate process against the
// public API (production profile). In the dev profile the same strategy runs
// inside cmd/exchange through ports.MMClient.
package main

import "fmt"

func main() {
	fmt.Println("mm: standalone mode is not implemented yet; the market maker runs inside cmd/exchange")
}
