//go:build !darwin && !linux

package main

import "errors"

func exchangeAtomic(a, b string) error { return errors.ErrUnsupported }
