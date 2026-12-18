// Docker CLI fixture for the Windows GUI smoke test.
package main

import (
	"fmt"
	"os"
)

func main() {
	if len(os.Args) < 2 {
		os.Exit(1)
	}
	switch os.Args[1] {
	case "ps":
		fmt.Println(`{"Names":"dm-0123456789abcdef01234567","Name":"Smoke app","State":"running","Status":"Up","Ports":""}`)
	case "container":
		fmt.Println("smoke-container")
	case "logs":
		fmt.Println("windows-smoke-log")
	case "exec":
		if len(os.Args) != 6 || os.Args[2] != "smoke-container" || os.Args[3] != "/bin/sh" ||
			os.Args[4] != "-c" || os.Args[5] != "echo smoke" {
			os.Exit(2)
		}
		fmt.Println("windows-smoke-exec")
	default:
		os.Exit(1)
	}
}
