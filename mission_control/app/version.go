package app

import "regexp"

var (
	versionTag = regexp.MustCompile(`^v\d+\.\d+\.\d+(-[0-9A-Za-z.]+)?$`)
	versionSHA = regexp.MustCompile(`^[0-9a-fA-F]{7,40}$`)
)

func HoustonVersion(tag, sha string) string {
	switch {
	case versionTag.MatchString(tag):
		return tag
	case versionSHA.MatchString(sha):
		return "source " + sha[:7]
	}
	return "dev"
}
