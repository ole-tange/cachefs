package cfs

import (
	"errors"
	"os"
	"sort"
)

func sortSlice[T any](s []T, less func(a, b T) bool) {
	sort.SliceStable(s, func(i, j int) bool { return less(s[i], s[j]) })
}

func asPathErr(err error, pe **os.PathError) bool { return errors.As(err, pe) }
func asLinkErr(err error, le **os.LinkError) bool { return errors.As(err, le) }

const renameExchange = 2 // RENAME_EXCHANGE
