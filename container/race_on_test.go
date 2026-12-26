//go:build race

package container

// raceBuild: a -race test binary links libc dynamically (the race runtime
// needs cgo), and the sandbox lets a job execute only the one program it
// names, not the dynamic loader, so the binary cannot run sandboxed. The
// real af binary is static.
const raceBuild = true
