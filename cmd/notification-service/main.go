package main

import (
	"log"

	"chitchat-go/internal/common"
	"github.com/nats-io/nats.go"
)

func main() {
	nc, err := nats.Connect(common.Env("NATS_URL", nats.DefaultURL))
	if err != nil {
		log.Fatal(err)
	}
	if _, err := nc.Subscribe("chat.message.send", func(msg *nats.Msg) {
		log.Printf("notification candidate from %s: %s", msg.Subject, string(msg.Data))
	}); err != nil {
		log.Fatal(err)
	}
	log.Println("go notification-service listening for NATS events")
	select {}
}
