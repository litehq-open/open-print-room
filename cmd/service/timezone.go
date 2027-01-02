package main

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
	_ "time/tzdata"
)

// The building time zone decides which local date a printed job belongs to.
// Windows has no time zone database, so the zone data is carried in the
// program through the standard library's time/tzdata package.
//
// The building time zone has no default. Until an admin sets it (or the
// config file names one), the service runs as usual but produces no page
// counts and says so with this plain message.

const buildingTimeZoneNotSetMessage = "The building time zone is not set yet. Set the building time zone first."

// serviceSettings is stored in data_dir/settings.json when an admin changes
// a setting on the settings page. The time zone overrides the config file;
// companies holds admin overrides only, not a copy of the config file.
type serviceSettings struct {
	BuildingTimeZone string            `json:"building_time_zone"`
	Companies        map[string]string `json:"companies,omitempty"`
}

func settingsPath(dataDir string) string {
	return filepath.Join(dataDir, "settings.json")
}

func loadSettings(dataDir string) (serviceSettings, error) {
	data, err := os.ReadFile(settingsPath(dataDir))
	if err != nil {
		if os.IsNotExist(err) {
			return serviceSettings{}, nil
		}
		return serviceSettings{}, errors.New("stored settings could not be read")
	}
	var st serviceSettings
	if err := json.Unmarshal(data, &st); err != nil {
		return serviceSettings{}, errors.New("stored settings could not be read")
	}
	return st, nil
}

func (s *Service) saveSettingsLocked() error {
	data, err := json.MarshalIndent(serviceSettings{
		BuildingTimeZone: s.timeZoneName,
		Companies:        s.companyOverrides,
	}, "", "  ")
	if err != nil {
		return err
	}
	return atomicWriteFile(settingsPath(s.dataDir), data)
}

// validateTimeZoneName checks an IANA time zone name against the zone data
// carried in the program. It never guesses: an empty or unknown name is
// refused.
func validateTimeZoneName(name string) (*time.Location, string, error) {
	name = strings.TrimSpace(name)
	if name == "" || name == "Local" {
		return nil, "", errors.New("that is not a known time zone")
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, "", errors.New("that is not a known time zone")
	}
	return loc, name, nil
}
