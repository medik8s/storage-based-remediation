package main

import (
	"testing"
	"time"

	"github.com/medik8s/storage-based-remediation/v5/internal/agent"
)

func TestBlockPerNodePetInterval(t *testing.T) {
	tests := []struct {
		name    string
		timeout time.Duration
		want    time.Duration
		wantErr bool
	}{
		{name: "below minimum", timeout: time.Second, wantErr: true},
		{name: "just below minimum", timeout: agent.MinWatchdogTimeout - time.Millisecond, wantErr: true},
		{name: "minimum keeps 3:1 margin", timeout: agent.MinWatchdogTimeout, want: agent.MinPetInterval},
		{name: "derived interval", timeout: 8 * time.Second, want: 2 * time.Second},
		{name: "default timeout", timeout: agent.WatchdogTimeoutDefault, want: 15 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := blockPerNodePetInterval(tt.timeout)
			if (err != nil) != tt.wantErr {
				t.Fatalf("blockPerNodePetInterval(%s) error = %v, wantErr %v", tt.timeout, err, tt.wantErr)
			}
			if !tt.wantErr && got != tt.want {
				t.Fatalf("blockPerNodePetInterval(%s) = %s, want %s", tt.timeout, got, tt.want)
			}
		})
	}
}
