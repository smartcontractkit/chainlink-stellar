package operations

import "fmt"

// RequireOwner checks a constructed contract's owner() readback. A missing
// owner means the instance was never constructed with this tool's args.
func RequireOwner(got *string, want string) error {
	if got == nil {
		return fmt.Errorf("owner is unset: the instance is uninitialized, deploy a new one with another deployer or salt")
	}
	if *got != want {
		return fmt.Errorf("owner is %s, expected %s", *got, want)
	}
	return nil
}

// RequireField checks one constructor-supplied value read back from chain.
func RequireField[T comparable](name string, got, want T) error {
	if got != want {
		return fmt.Errorf("%s is %v, expected %v", name, got, want)
	}
	return nil
}
