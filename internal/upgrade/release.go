// Package upgrade finds zoorikctl's latest release and how this copy was installed, and upgrades it that way.
package upgrade

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/getzoorik/zoorikctl/internal/api"
	"github.com/getzoorik/zoorikctl/internal/refusal"
	"github.com/getzoorik/zoorikctl/internal/text"
)

// ReleasesPage is where zoorikctl's releases are published.
const ReleasesPage = "https://github.com/getzoorik/zoorikctl/releases"

// BaseURL is where releases are looked up and downloaded from; tests point it at their own server.
var BaseURL = ReleasesPage

const lookupTimeout = 30 * time.Second

var releaseTag = regexp.MustCompile(`^v(\d+)\.(\d+)\.(\d+)$`)

// Released reports whether version is a release's tag, vMAJOR.MINOR.PATCH.
func Released(version string) bool {
	_, ok := parts(version)
	return ok
}

// Newer reports whether latest is a later release than installed.
func Newer(latest, installed string) bool {
	next, ok := parts(latest)
	current, known := parts(installed)
	if !ok || !known {
		return false
	}
	for index := range next {
		if next[index] != current[index] {
			return next[index] > current[index]
		}
	}
	return false
}

func parts(version string) ([3]int, bool) {
	var numbers [3]int
	match := releaseTag.FindStringSubmatch(version)
	if match == nil {
		return numbers, false
	}
	for index, digits := range match[1:] {
		number, err := strconv.Atoi(digits)
		if err != nil {
			return numbers, false
		}
		numbers[index] = number
	}
	return numbers, true
}

// Latest asks GitHub for the latest release's tag. GitHub answers /releases/latest with a redirect to the release's
// page, /releases/tag/<tag>, which is read without following it, as install.sh does: it is not rate limited the way
// GitHub's API is.
func Latest(ctx context.Context) (string, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, BaseURL+"/latest", nil)
	if err != nil {
		return "", lookupFailed(err)
	}
	request.Header.Set("User-Agent", api.UserAgent())
	client := &http.Client{Timeout: lookupTimeout, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	response, err := client.Do(request)
	if err != nil {
		return "", lookupFailed(err)
	}
	_ = response.Body.Close()
	_, tag, found := strings.Cut(response.Header.Get("Location"), "/tag/")
	if !found || !Released(tag) {
		return "", lookupFailed(fmt.Errorf("GitHub answered HTTP %d without naming a release", response.StatusCode))
	}
	return tag, nil
}

func lookupFailed(err error) error {
	return unreachable("zoorikctl could not find its latest release on GitHub.", err)
}

// unreachable says that what failed because GitHub could not be reached, and that nothing has been changed.
func unreachable(what string, err error) error {
	return refusal.New(refusal.CodeControlPlane, what,
		"Check this machine's network and proxy, then run this command again. Nothing has been changed.").
		WithDetail("Reason: " + text.OneLine(err.Error()))
}
