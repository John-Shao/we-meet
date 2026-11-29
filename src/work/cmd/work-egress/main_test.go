package main

import "testing"

func TestEgressMetricsAddrMustBeLoopback(t *testing.T) {
	for _, address := range []string{"127.0.0.1:19095", "[::1]:19095"} {
		if !loopbackListenAddr(address) {
			t.Fatalf("expected loopback address %q", address)
		}
	}
	for _, address := range []string{"localhost:19095", "0.0.0.0:19095", "192.0.2.1:19095", "19095", ":19095"} {
		if loopbackListenAddr(address) {
			t.Fatalf("unexpected loopback address %q", address)
		}
	}
}
