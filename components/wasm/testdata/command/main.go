// A real wasip1 guest used by the runtime and application integration tests.
package main

import (
	"bufio"
	"bytes"
	"io"
	"os"
)

func main() {
	reader := bufio.NewReader(os.Stdin)
	line, _ := reader.ReadBytes('\n')
	switch string(bytes.TrimSpace(line)) {
	case `{"type":"input","value":"fetch"}`:
		os.Stdout.WriteString(`{"type":"host_`)
		os.Stdout.WriteString(`fetch","url":"https://one.test/data"}` + "\n")
		response, _ := reader.ReadBytes('\n')
		os.Stdout.WriteString(`{"type":"result","value":`)
		os.Stdout.Write(bytes.TrimSpace(response))
		os.Stdout.WriteString("}\n")
	case `"loop"`:
		for {
		}
	case `"exit"`:
		os.Exit(3)
	case `"extra"`:
		os.Stdout.WriteString("1 2")
	case `"noisy"`:
		os.Stderr.Write(bytes.Repeat([]byte{'X'}, 65537))
	case `"large"`:
		os.Stdout.Write(bytes.Repeat([]byte{'X'}, 4096))
	case `"env"`:
		if len(os.Environ()) > 0 {
			os.Exit(4)
		}
		if _, err := os.ReadFile("/etc/hosts"); err == nil {
			os.Exit(5)
		}
		os.Stdout.WriteString("true")
	default:
		os.Stdout.Write(line)
		io.Copy(os.Stdout, reader)
	}
}
