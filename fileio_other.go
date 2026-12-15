//go:build !unix

package main

// openNonBlock: no FIFOs to worry about here; openRegular still refuses
// anything that isn't a regular file.
const openNonBlock = 0
