// remote-cache-hashpw reads a token or password and prints its bcrypt hash,
// suitable for the `password:` field of remote-cache's users.yaml. Input comes
// from a TTY prompt, stdin or -file, never from arguments.
//
// Usage:
//
//	remote-cache-hashpw                  # prompt with no echo (TTY)
//	remote-cache-hashpw < token          # read first line of stdin
//	remote-cache-hashpw -file token      # read first line of a file
package main

import (
	"bufio"
	"flag"
	"fmt"
	"os"

	"golang.org/x/crypto/bcrypt"
	"golang.org/x/term"
)

// cost must match auth.Cost, the only cost the server accepts.
const cost = 12

func main() {
	file := flag.String("file", "", "read the first line from this file instead of stdin")
	flag.Parse()

	in := os.Stdin
	if *file != "" {
		f, err := os.Open(*file)
		if err != nil {
			fmt.Fprintln(os.Stderr, "open input:", err)
			os.Exit(1)
		}
		defer f.Close()
		in = f
	}
	pw, err := readPassword(in)
	if err != nil {
		fmt.Fprintln(os.Stderr, "read password:", err)
		os.Exit(1)
	}
	if len(pw) == 0 {
		fmt.Fprintln(os.Stderr, "empty password")
		os.Exit(1)
	}

	hash, err := bcrypt.GenerateFromPassword(pw, cost)
	if err != nil {
		fmt.Fprintln(os.Stderr, "hash:", err)
		os.Exit(1)
	}
	fmt.Println(string(hash))
}

func readPassword(in *os.File) ([]byte, error) {
	fd := int(in.Fd())
	if term.IsTerminal(fd) {
		fmt.Fprint(os.Stderr, "Password: ")
		pw, err := term.ReadPassword(fd)
		fmt.Fprintln(os.Stderr)
		return pw, err
	}
	sc := bufio.NewScanner(in)
	if !sc.Scan() {
		if err := sc.Err(); err != nil {
			return nil, err
		}
		return nil, nil
	}
	return sc.Bytes(), nil
}
