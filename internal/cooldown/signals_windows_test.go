package cooldown

// See signals_windows.go: there is nothing to forward on Windows.
func signalChild(string) int { return 2 }
