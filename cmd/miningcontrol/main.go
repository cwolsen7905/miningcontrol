// Command miningcontrol watches and controls AxeOS (Bitaxe) miners on the LAN.
package main

import (
	"log"

	"miningcontrol/internal/app"
)

func main() {
	if err := app.Run(); err != nil {
		log.Fatal(err)
	}
}
