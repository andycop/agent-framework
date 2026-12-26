//go:build race

package board

// raceBuild: the race detector slows every step several times over, so a
// test that times scripted delays against a short limit cannot hold.
const raceBuild = true
