// Copyright 2026 Brynko Technologies
// SPDX-License-Identifier: AGPL-3.0-only

package traffic

import "strings"

const months = "JanFebMarAprMayJunJulAugSepOctNovDec"

// epoch reads a time of the log as seconds since 1970. zone is used for a time without one.
func epoch(s, as string, zone int64) (int64, bool) {
	switch as {
	case "epoch", "epoch_ms":
		n, ok := leadingNumber(s)
		if as == "epoch_ms" {
			n /= 1000
		}
		if !ok || n > 1e18 { // past what can be counted in: not a time
			return 0, false
		}
		return int64(n), true
	case "clf":
		return clfTime(s, zone)
	}
	return isoTime(s, zone)
}

// clfTime reads 15/Dec/2026:10:24:00 +0530, where a fraction and the zone may be missing.
func clfTime(s string, zone int64) (int64, bool) {
	if !shaped(s, "00/Aaa/0000:00:00:00") {
		return 0, false
	}
	month := strings.Index(months, s[3:6])
	if month < 0 || month%3 != 0 {
		return 0, false
	}
	rest := skipFraction(s[20:], ".")
	if strings.HasPrefix(rest, " ") {
		zone = offset(rest[1:], zone)
	}
	return seconds(num(s[7:11]), int64(month/3+1), num(s[0:2]), s[12:20], zone)
}

// isoTime reads 2026-12-15T10:24:00.123+05:30, with T or a space, and Z, a zone or nothing.
func isoTime(s string, zone int64) (int64, bool) {
	if !shaped(s, "0000-00-00?00:00:00") || s[10] != 'T' && s[10] != ' ' {
		return 0, false
	}
	rest := skipFraction(s[19:], ".,")
	if strings.HasPrefix(rest, "Z") {
		zone = 0
	} else {
		zone = offset(rest, zone)
	}
	return seconds(num(s[0:4]), num(s[5:7]), num(s[8:10]), s[11:19], zone)
}

// shaped reports whether s starts like the pattern: 0 is a digit, A a capital letter, a a
// small one, ? anything, and the rest are themselves.
func shaped(s, pattern string) bool {
	if len(s) < len(pattern) {
		return false
	}
	for i := range len(pattern) {
		c, ok := s[i], false
		switch pattern[i] {
		case '0':
			ok = digit(c)
		case 'A':
			ok = c >= 'A' && c <= 'Z'
		case 'a':
			ok = c >= 'a' && c <= 'z'
		case '?':
			ok = true
		default:
			ok = c == pattern[i]
		}
		if !ok {
			return false
		}
	}
	return true
}

func skipFraction(s, marks string) string {
	if s != "" && strings.IndexByte(marks, s[0]) >= 0 {
		if i := digits(s, 1); i > 1 {
			return s[i:]
		}
	}
	return s
}

// offset reads +0530 or +05:30 in seconds; anything else keeps zone.
func offset(s string, zone int64) int64 {
	if !shaped(s, "?00") || s[0] != '+' && s[0] != '-' {
		return zone
	}
	minutes := strings.TrimPrefix(s[3:], ":")
	if !shaped(minutes, "00") {
		return zone
	}
	out := num(s[1:3])*3600 + num(minutes[:2])*60
	if s[0] == '-' {
		return -out
	}
	return out
}

// num reads digits already checked.
func num(s string) int64 {
	var n int64
	for i := range len(s) {
		n = n*10 + int64(s[i]-'0')
	}
	return n
}

// seconds puts a date and a clock ("10:24:00") together.
func seconds(y, m, d int64, clock string, zone int64) (int64, bool) {
	hh, mm, ss := num(clock[0:2]), num(clock[3:5]), num(clock[6:8])
	if m < 1 || m > 12 || d < 1 || d > 31 || hh > 23 || mm > 59 || ss > 60 {
		return 0, false
	}
	return days(y, m, d)*86400 + hh*3600 + mm*60 + ss - zone, true
}

// days counts from 1970-01-01 in the Gregorian calendar with whole numbers only, the same way
// in every program that reads these logs (so 31 February is the same day in all of them).
func days(y, m, d int64) int64 {
	if m <= 2 {
		y--
	}
	era := Floor(y, 400) / 400
	yoe := y - era*400
	mp := m + 9
	if m > 2 {
		mp = m - 3
	}
	doy := (153*mp+2)/5 + d - 1
	return era*146097 + yoe*365 + yoe/4 - yoe/100 + doy - 719468
}

// Floor is the start of the slot of length step that at falls in, also before 1970.
func Floor(at, step int64) int64 {
	r := at % step
	if r < 0 {
		r += step
	}
	return at - r
}
