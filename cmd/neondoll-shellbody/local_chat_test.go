package main

import (
	"bufio"
	"slices"
	"strings"
	"testing"
)

func TestLocalChatRequiresEnterForCommands(t *testing.T) {
	for _, input := range []string{"/new", "/close", "/new\n/close\r\n/new"} {
		t.Run(input, func(t *testing.T) {
			scanner := bufio.NewScanner(strings.NewReader(input))
			scanner.Split(scanCompleteChatLine)
			var got []string
			for scanner.Scan() {
				got = append(got, scanner.Text())
			}
			var want []string
			if strings.Contains(input, "\n") {
				want = []string{"/new", "/close"}
			}
			if err := scanner.Err(); err != nil || !slices.Equal(got, want) {
				t.Fatalf("scanned %q (%v), want %q", got, err, want)
			}
		})
	}
}
