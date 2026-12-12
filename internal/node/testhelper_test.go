package node

import "os"

// runTestHelper runs the test binary as a helper process when the test that started it asks
// (NODE_TEST_HELPER); ok=false otherwise.
func runTestHelper() (int, bool) {
	switch os.Getenv("NODE_TEST_HELPER") {
	case "exit-sequence":
		// Exits with the next status of NODE_TEST_CODES (one per run, counted in NODE_TEST_COUNT).
		f := os.Getenv("NODE_TEST_COUNT")
		b, _ := os.ReadFile(f)
		n := len(b)
		_ = os.WriteFile(f, append(b, 'x'), 0o600)
		codes := []byte(os.Getenv("NODE_TEST_CODES"))
		if n >= len(codes) {
			return 0, true
		}
		switch codes[n] {
		case 'f':
			return ExitFailed, true
		case 'c':
			return ExitConfig, true
		}
		return 0, true
	}
	return 0, false
}
