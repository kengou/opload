//go:build !cgo

package main

// The sign-in through the 1Password app needs cgo, and without it the build
// would succeed and fail only when it runs. The name below is not defined.
var _ = opload_needs_cgo_for_the_1Password_SDK
