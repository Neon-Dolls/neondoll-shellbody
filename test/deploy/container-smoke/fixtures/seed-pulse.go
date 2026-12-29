//go:build ignore

package main

import (
	"context"
	"encoding/json"
	"log"
	"time"

	persistence "github.com/Neon-Dolls/neondoll/Core/Persistence"
	pulse "github.com/Neon-Dolls/neondoll/Core/Pulse"
)

func main() {
	s, err := persistence.NewStore("/state/data/neondoll.db")
	if err != nil {
		log.Fatal(err)
	}
	defer s.Close()
	cp, err := json.Marshal(pulse.PulseCheckpoint{DollID: "default", LastCognitionAt: time.Now().Add(-time.Minute)})
	if err != nil {
		log.Fatal(err)
	}
	if err := s.(persistence.CheckpointStore).SavePulseCheckpoint(context.Background(), "default", cp); err != nil {
		log.Fatal(err)
	}
	log.Println("Seeded test-only Pulse idle baseline")
}
