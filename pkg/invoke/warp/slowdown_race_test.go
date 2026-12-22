//go:build race

package warp_test

// slowdown is how many times longer the Python interpreter takes under the race
// detector, on a box the rest of a race run is loading too.
const slowdown = 30
