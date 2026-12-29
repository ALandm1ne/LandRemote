//go:build !windows && !darwin

package main

func lockStore(string) (func(), error) {
	otherPolicyWrite.Lock()
	return otherPolicyWrite.Unlock, nil
}
