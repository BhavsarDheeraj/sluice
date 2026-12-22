//go:build !(darwin && cgo)

package main

// footprintKB is only available on macOS with cgo; elsewhere the footprint
// columns are written as NA.
func footprintKB(pid int) int64 { return -1 }
