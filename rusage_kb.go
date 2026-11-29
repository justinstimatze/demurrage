//go:build unix && !darwin

package main

// Linux and the BSDs report ru_maxrss in KB.
const maxrssPerKB = 1
