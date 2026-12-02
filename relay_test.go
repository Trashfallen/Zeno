package main

import (
	"errors"
	"strings"
	"testing"
)

// адрес своего сервера не должен попадать в текст ошибок (журнал, экран)
func TestHideRelay(t *testing.T) {
	got := hideRelayWith("zeno+wss://relay.example.test:7000/ws?k=secretkey0123456789",
		errors.New(`dial tcp relay.example.test:7000: connectex: refused; GET "wss://relay.example.test:7000/ws?k=secretkey0123456789"`))
	for _, bad := range []string{"relay.example.test", "7000", "secretkey"} {
		if strings.Contains(got.Error(), bad) {
			t.Fatalf("в ошибке осталось %q: %v", bad, got)
		}
	}
}
