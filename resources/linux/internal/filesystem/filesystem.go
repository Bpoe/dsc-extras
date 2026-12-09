// Package filesystem reconciles regular files and directories on Linux.
package filesystem

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"slices"
	"strconv"

	"golang.org/x/sys/unix"
)

type Desired struct {
	Path          string   `json:"path"`
	Exist         *bool    `json:"_exist"`
	Owner         *string  `json:"owner"`
	Group         *string  `json:"group"`
	Mode          *string  `json:"mode"`
	Content       *Content `json:"content"`
	ContentBase64 *Content `json:"contentBase64"`
	SourcePath    *string  `json:"sourcePath"`
}

type State struct {
	Path           string `json:"path"`
	Exist          bool   `json:"_exist"`
	Owner          string `json:"owner,omitempty"`
	Group          string `json:"group,omitempty"`
	Mode           string `json:"mode,omitempty"`
	InDesiredState *bool  `json:"_inDesiredState,omitempty"`
}

type metadata struct {
	uid, gid int
	mode     int
}

func (d Desired) metadata() (metadata, error) {
	m := metadata{-1, -1, -1}
	var err error
	if d.Owner != nil {
		m.uid, err = identity(*d.Owner, func(name string) (string, error) {
			u, err := user.Lookup(name)
			if err != nil {
				return "", err
			}
			return u.Uid, nil
		})
		if err != nil {
			return m, errors.New("invalid or unknown owner")
		}
	}
	if d.Group != nil {
		m.gid, err = identity(*d.Group, func(name string) (string, error) {
			g, err := user.LookupGroup(name)
			if err != nil {
				return "", err
			}
			return g.Gid, nil
		})
		if err != nil {
			return m, errors.New("invalid or unknown group")
		}
	}
	if d.Mode != nil {
		mode := *d.Mode
		bits, err := strconv.ParseUint(mode, 8, 12)
		if err != nil || (len(mode) != 3 && len(mode) != 4) {
			return m, errors.New("mode must contain three or four octal digits")
		}
		m.mode = int(bits)
	}
	return m, nil
}

func identity(name string, lookup func(string) (string, error)) (int, error) {
	id, err := strconv.ParseUint(name, 10, 32)
	if err != nil {
		number, err := lookup(name)
		if err != nil {
			return -1, err
		}
		id, err = strconv.ParseUint(number, 10, 32)
		if err != nil {
			return -1, err
		}
	}
	if id == 1<<32-1 {
		return -1, errors.New("invalid identity")
	}
	return int(id), nil
}

func (m metadata) differences(stat *unix.Stat_t, differences []string) []string {
	if m.uid >= 0 && (stat == nil || uint32(m.uid) != stat.Uid) {
		differences = append(differences, "owner")
	}
	if m.gid >= 0 && (stat == nil || uint32(m.gid) != stat.Gid) {
		differences = append(differences, "group")
	}
	if m.mode >= 0 && (stat == nil || uint32(m.mode) != stat.Mode&07777) {
		differences = append(differences, "mode")
	}
	return differences
}

func state(path string, stat *unix.Stat_t) State {
	actual := State{Path: path, Exist: stat != nil}
	if stat == nil {
		return actual
	}
	actual.Owner = strconv.FormatUint(uint64(stat.Uid), 10)
	actual.Group = strconv.FormatUint(uint64(stat.Gid), 10)
	if u, err := user.LookupId(actual.Owner); err == nil {
		actual.Owner = u.Username
	}
	if g, err := user.LookupGroupId(actual.Group); err == nil {
		actual.Group = g.Name
	}
	actual.Mode = fmt.Sprintf("%04o", stat.Mode&07777)
	return actual
}

// Reconcile returns observed state and the differences found before any mutation.
func Reconcile(operation string, directory bool, desired Desired) (State, []string, error) {
	if err := desired.validateContent(directory); err != nil {
		return State{}, nil, err
	}
	parent, name, err := openParent(desired.Path)
	if err != nil {
		return State{}, nil, err
	}
	if parent >= 0 {
		defer unix.Close(parent)
	}
	fd, stat, err := openEntry(parent, name, directory)
	if err != nil {
		return State{}, nil, err
	}
	if fd >= 0 {
		defer unix.Close(fd)
		if !directory && stat.Nlink != 1 {
			return State{}, nil, errors.New("regular file must have exactly one hard link")
		}
	}
	differences := []string{}
	if operation == "get" {
		return state(desired.Path, stat), differences, nil
	}

	wantExist := desired.Exist == nil || *desired.Exist
	if wantExist != (stat != nil) {
		differences = append(differences, "_exist")
	}
	if !wantExist {
		if operation == "set" && stat != nil {
			if err := removeEntry(parent, name, fd, directory); err != nil {
				return State{}, nil, err
			}
			stat = nil
		}
		return state(desired.Path, stat), differences, nil
	}

	m, err := desired.metadata()
	if err != nil {
		return State{}, nil, err
	}
	differences = m.differences(stat, differences)
	content, property, err := desired.content()
	if err != nil {
		return State{}, nil, err
	}
	if property != "" {
		if content.file != nil {
			defer content.file.Close()
		}
		equal := false
		if stat != nil {
			current, err := os.Open(fdPath(fd))
			if err != nil {
				return State{}, nil, fsError("read existing file", err)
			}
			defer current.Close()
			equal, err = content.matches(current)
			if err != nil {
				return State{}, nil, err
			}
		}
		if !equal {
			differences = append(differences, property)
		}
	}
	if operation != "set" || len(differences) == 0 {
		return state(desired.Path, stat), differences, nil
	}
	if parent < 0 {
		return State{}, nil, errors.New("destination parent does not exist")
	}
	switch {
	case !directory && (stat == nil || slices.Contains(differences, property)):
		stat, err = replaceFile(parent, name, fd, stat, m, content)
	case stat == nil:
		stat, err = makeDirectory(parent, name, m)
	default:
		stat, err = setMetadata(parent, name, fd, directory, m)
	}
	if err != nil {
		return State{}, nil, err
	}
	return state(desired.Path, stat), differences, nil
}
