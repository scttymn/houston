package models

import (
	"regexp"
	"strconv"
	"time"
	_ "time/tzdata"
)

var release = regexp.MustCompile(`^v(\d+)\.(\d+)\.(\d+)$`)

func IsRelease(version string) bool { return release.MatchString(version) }

func NewerRelease(current, latest string) string {
	c, l := release.FindStringSubmatch(current), release.FindStringSubmatch(latest)
	if c == nil || l == nil {
		return ""
	}
	for i := 1; i <= 3; i++ {
		cn, _ := strconv.Atoi(c[i])
		ln, _ := strconv.Atoi(l[i])
		if ln != cn {
			if ln > cn {
				return latest
			}
			return ""
		}
	}
	return ""
}

func ValidTimeZone(zone string) bool {
	if zone == "" || zone == "Local" {
		return false
	}
	_, err := time.LoadLocation(zone)
	return err == nil
}
