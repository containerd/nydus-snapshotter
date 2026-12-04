/*
 * Copyright (c) 2023. Nydus Developers. All rights reserved.
 *
 * SPDX-License-Identifier: Apache-2.0
 */

package tool

import (
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestFindZombie(t *testing.T) {
	s, err := GetProcessRunningState(1)

	assert.NoError(t, err)

	assert.Contains(t, []string{"Ss", "S"}, s)
}

func TestGetProcessStartTime(t *testing.T) {
	first, err := GetProcessStartTime(os.Getpid())
	assert.NoError(t, err)
	assert.NotZero(t, first)

	// The start time of a running process never changes.
	second, err := GetProcessStartTime(os.Getpid())
	assert.NoError(t, err)
	assert.Equal(t, first, second)

	_, err = GetProcessStartTime(-1)
	assert.Error(t, err)
}

func TestParseProcessStartTime(t *testing.T) {
	// Fields 3..22: state plus 18 fields plus starttime (987654321).
	const trailingFields = " S 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 987654321 23 24"

	got, err := parseProcessStartTime([]byte("42 (nydusd)" + trailingFields))
	assert.NoError(t, err)
	assert.Equal(t, uint64(987654321), got)

	// comm containing spaces and closing parentheses must split on the last ')'.
	got, err = parseProcessStartTime([]byte("42 (nydus)d (v2))" + trailingFields))
	assert.NoError(t, err)
	assert.Equal(t, uint64(987654321), got)

	_, err = parseProcessStartTime([]byte("42 nydusd" + trailingFields))
	assert.Error(t, err)

	_, err = parseProcessStartTime([]byte("42 (nydusd) S 1 2 3"))
	assert.Error(t, err)

	_, err = parseProcessStartTime([]byte("42 (nydusd) S 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 notanumber"))
	assert.Error(t, err)
}
