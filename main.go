package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/joho/godotenv"
	"golang.org/x/crypto/ssh"
)

func fatal(format string, args ...interface{}) {
	fmt.Fprintf(os.Stderr, "Error: "+format+"\n", args...)
	os.Exit(1)
}

func main() {
	command := flag.String("c", "", "Ruckus rkscli command to execute")
	flag.Parse()

	if *command == "" {
		fmt.Println("Usage: ruckus -c '<command>'")
		fmt.Println()
		fmt.Println("Examples:")
		fmt.Println("  ruckus -c 'help'")
		fmt.Println("  ruckus -c 'help systemgroup'")
		fmt.Println("  ruckus -c 'get devicename'")
		fmt.Println("  ruckus -c 'get sysinfo'")
		fmt.Println("  ruckus -c 'get boarddata'")
		fmt.Println("  ruckus -c 'get version'")
		fmt.Println("  ruckus -c 'get stainfo'")
		fmt.Println()
		fmt.Println("Environment variables:")
		fmt.Println("  RUCKUS_HOST      AP IP address (required)")
		fmt.Println("  RUCKUS_USER      SSH username (required)")
		fmt.Println("  RUCKUS_PASSWORD  SSH password (required)")
		fmt.Println("  RUCKUS_PORT      SSH port (default: 22)")
		os.Exit(1)
	}

	// Load .env if present
	_ = godotenv.Load()

	host := os.Getenv("RUCKUS_HOST")
	user := os.Getenv("RUCKUS_USER")
	password := os.Getenv("RUCKUS_PASSWORD")
	port := os.Getenv("RUCKUS_PORT")

	var missing []string
	if host == "" {
		missing = append(missing, "RUCKUS_HOST")
	}
	if user == "" {
		missing = append(missing, "RUCKUS_USER")
	}
	if password == "" {
		missing = append(missing, "RUCKUS_PASSWORD")
	}
	if len(missing) > 0 {
		fatal("Missing required environment variables: %s", strings.Join(missing, ", "))
	}

	if port == "" {
		port = "22"
	}

	config := &ssh.ClientConfig{
		User: user,
		Auth: []ssh.AuthMethod{
			ssh.Password(password),
			ssh.KeyboardInteractive(func(user, instruction string, questions []string, echos []bool) ([]string, error) {
				answers := make([]string, len(questions))
				for i := range questions {
					answers[i] = password
				}
				return answers, nil
			}),
		},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		HostKeyAlgorithms: []string{
			"ssh-rsa",
			"rsa-sha2-256",
			"rsa-sha2-512",
			"ssh-ed25519",
			"ecdsa-sha2-nistp256",
		},
		Config: ssh.Config{
			KeyExchanges: []string{
				"diffie-hellman-group-exchange-sha256",
				"diffie-hellman-group14-sha256",
				"diffie-hellman-group14-sha1",
				"diffie-hellman-group1-sha1",
			},
		},
		Timeout: 10 * time.Second,
	}

	address := fmt.Sprintf("%s:%s", host, port)

	client, err := ssh.Dial("tcp", address, config)
	if err != nil {
		fatal("Failed to connect to %s: %v", address, err)
	}
	defer client.Close()

	session, err := client.NewSession()
	if err != nil {
		fatal("Failed to create SSH session: %v", err)
	}
	defer session.Close()

	modes := ssh.TerminalModes{
		ssh.ECHO:          0,
		ssh.TTY_OP_ISPEED: 14400,
		ssh.TTY_OP_OSPEED: 14400,
	}

	if err := session.RequestPty("xterm", 80, 200, modes); err != nil {
		fatal("Failed to request PTY: %v", err)
	}

	stdin, err := session.StdinPipe()
	if err != nil {
		fatal("Failed to get stdin pipe: %v", err)
	}

	stdout, err := session.StdoutPipe()
	if err != nil {
		fatal("Failed to get stdout pipe: %v", err)
	}

	if err := session.Shell(); err != nil {
		fatal("Failed to start shell: %v", err)
	}

	buf := make([]byte, 4096)
	readCh := make(chan string, 100)
	errCh := make(chan error, 1)
	done := make(chan struct{})

	go func() {
		for {
			select {
			case <-done:
				return
			default:
				n, err := stdout.Read(buf)
				if err != nil {
					select {
					case errCh <- err:
					default:
					}
					return
				}
				readCh <- string(buf[:n])
			}
		}
	}()

	// Collect all initial output to detect prompt type
	var initialOutput strings.Builder
	promptTimeout := time.After(10 * time.Second)
	needsShellLogin := false

waitPrompt:
	for {
		select {
		case chunk := <-readCh:
			initialOutput.WriteString(chunk)
			output := initialOutput.String()

			// Debug: print what we see
			// fmt.Fprintf(os.Stderr, "DEBUG: %q\n", chunk)

			// Check for shell-based login prompt (Ruckus rkscli style)
			if strings.Contains(output, "Please login:") {
				needsShellLogin = true
				fmt.Fprintf(stdin, "%s\n", user)
				continue
			}
			if needsShellLogin && strings.Contains(output, "password") {
				fmt.Fprintf(stdin, "%s\n", password)
				continue
			}

			// Check for rkscli prompt (Ruckus SmartZone/Standalone AP)
			if strings.Contains(output, "rkscli:") {
				break waitPrompt
			}
			// Check for Ruckus Unleashed prompt
			if strings.Contains(output, ">") || strings.Contains(output, "#") {
				break waitPrompt
			}

		case <-promptTimeout:
			close(done)
			fmt.Fprintf(os.Stderr, "Initial output received:\n%s\n", initialOutput.String())
			fatal("Timeout waiting for Ruckus prompt (expected 'rkscli:', '>' or '#')")

		case err := <-errCh:
			close(done)
			fatal("Connection closed unexpectedly: %v", err)
		}
	}

	// Send command
	fmt.Fprintf(stdin, "%s\n", *command)

	// Read output
	var output strings.Builder
	timeout := time.After(30 * time.Second)
	lastRead := time.Now()
	seenContent := false

readLoop:
	for {
		select {
		case chunk := <-readCh:
			lastRead = time.Now()
			output.WriteString(chunk)

			// Handle paging (--More--)
			if strings.Contains(strings.ToLower(chunk), "more") {
				fmt.Fprintf(stdin, " ")
				continue
			}

			if strings.Contains(chunk, "\n") {
				seenContent = true
			}

			// Check if we got the prompt back
			if seenContent {
				trimmed := strings.TrimRight(output.String(), " \r\n")
				// rkscli prompt ends with "rkscli:"
				if strings.HasSuffix(trimmed, "rkscli:") {
					break readLoop
				}
				// Unleashed prompt ends with # or >
				if strings.HasSuffix(trimmed, "#") || strings.HasSuffix(trimmed, ">") {
					break readLoop
				}
				// Check for OK (rkscli command success)
				lines := strings.Split(trimmed, "\n")
				if len(lines) > 0 {
					lastLine := strings.TrimSpace(lines[len(lines)-1])
					if lastLine == "OK" || strings.HasPrefix(lastLine, "rkscli:") {
						break readLoop
					}
				}
			}

		case <-errCh:
			break readLoop

		case <-timeout:
			break readLoop

		default:
			if time.Since(lastRead) > 1*time.Second && output.Len() > 0 {
				break readLoop
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	close(done)

	// Clean and print output
	result := output.String()
	lines := strings.Split(result, "\n")

	// Remove first line (echoed command) and last line (prompt)
	if len(lines) > 2 {
		lines = lines[1 : len(lines)-1]
	}

	for _, line := range lines {
		line = strings.TrimRight(line, "\r")
		// Skip prompt lines
		if strings.HasPrefix(strings.TrimSpace(line), "rkscli:") {
			continue
		}
		if line != "" {
			fmt.Println(line)
		}
	}

	fmt.Fprintf(stdin, "exit\n")
}
