package volumes

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/scttymn/gantry/db"

	"github.com/scttymn/houston/mission_control/app/models"
	"github.com/scttymn/houston/mission_control/app/services/dockercmd"
)

type Placement struct {
	DB     *db.DB
	Docker dockercmd.Runner
	Tools  string
}

type option struct{ key, value string }

func (pl Placement) Place(ctx context.Context, p models.Project, generation int64, vols []models.Volume) error {
	g := models.Generation{Project: p.Name, Number: generation}
	q := models.New(pl.DB.Write)
	for _, v := range vols {
		if err := q.EnsureProjectVolume(ctx, models.EnsureProjectVolumeParams{ProjectID: p.ID, Name: v.Name}); err != nil {
			return err
		}
		volume, err := q.ProjectVolumeByName(ctx, models.ProjectVolumeByNameParams{ProjectID: p.ID, Name: v.Name})
		if err != nil {
			return err
		}
		var location *models.StorageLocation
		if volume.LocationID.Valid {
			l, err := q.StorageLocationByID(ctx, volume.LocationID.Int64)
			if err != nil {
				return err
			}
			location = &l
		}
		name := g.Volume(v.Name)
		want := options(location, g.Directory(v.Name))
		code, out := pl.run(ctx, "volume", "inspect", "--format", "{{json .Options}}", name)
		if code == 0 {
			var have map[string]string
			json.Unmarshal([]byte(out), &have)
			if have["type"] != value(want, "type") || have["device"] != value(want, "device") {
				where, err := pl.describe(ctx, have)
				if err != nil {
					return err
				}
				return models.Refused{Msg: fmt.Sprintf("%s already exists on %s, not %s; Houston doesn't move volumes yet: choose %s, or move it yourself", name, where, whereWords(location), where)}
			}
		} else {
			if location != nil {
				if err := pl.makeDirectory(ctx, *location, g, v.Name); err != nil {
					return err
				}
			}
			args := []string{"volume", "create"}
			if len(want) > 0 {
				args = append(args, "--driver", "local")
				for _, o := range want {
					args = append(args, "--opt", o.key+"="+o.value)
				}
			}
			if code, out := pl.run(ctx, append(args, name)...); code != 0 {
				return models.Refused{Msg: fmt.Sprintf("couldn't create %s: %s", name, strings.TrimSpace(out))}
			}
		}
		now := time.Now()
		if err := q.MarkVolumePlaced(ctx, models.MarkVolumePlacedParams{PlacedAt: sql.NullTime{Time: now, Valid: true}, UpdatedAt: now, ID: volume.ID}); err != nil {
			return err
		}
	}
	return nil
}

func options(l *models.StorageLocation, directory string) []option {
	switch {
	case l == nil:
		return nil
	case l.Kind == "nfs":
		s := l.Settings.V
		return []option{{"type", "nfs"}, {"o", "addr=" + s["server"] + ",rw,nfsvers=4"}, {"device", ":" + s["export"] + "/" + directory}}
	case l.Kind == "local":
		return []option{{"type", "none"}, {"o", "bind"}, {"device", l.Settings.V["path"] + "/" + directory}}
	}
	return nil
}

func value(opts []option, key string) string {
	for _, o := range opts {
		if o.key == key {
			return o.value
		}
	}
	return ""
}

func whereWords(l *models.StorageLocation) string {
	if l == nil {
		return "local disk"
	}
	return l.Name
}

func (pl Placement) describe(ctx context.Context, have map[string]string) (string, error) {
	device := have["device"]
	if device == "" {
		return "local disk", nil
	}
	locations, err := models.New(pl.DB.Read).LiveStorageLocations(ctx)
	if err != nil {
		return "", err
	}
	for _, l := range locations {
		prefix := l.Settings.V["path"] + "/"
		if l.Kind == "nfs" {
			prefix = ":" + l.Settings.V["export"] + "/"
		}
		if strings.HasPrefix(device, prefix) {
			return l.Name, nil
		}
	}
	return device, nil
}

func volumeName(l models.StorageLocation) string { return "houston-storage-" + l.Name }

func (pl Placement) makeDirectory(ctx context.Context, l models.StorageLocation, g models.Generation, volume string) error {
	root := l.Settings.V["path"]
	if l.Kind == "nfs" {
		root = volumeName(l)
		if code, _ := pl.run(ctx, "volume", "inspect", root); code != 0 {
			s := l.Settings.V
			if code, out := pl.run(ctx, "volume", "create", "--driver", "local", "--opt", "type=nfs", "--opt", "o=addr="+s["server"]+",rw,nfsvers=4",
				"--opt", "device=:"+s["export"], root); code != 0 {
				return models.Refused{Msg: fmt.Sprintf("couldn't reach %s's NFS volume: %s", l.Name, strings.TrimSpace(out))}
			}
		}
	}
	code, out := pl.run(ctx, "run", "--rm", "--user", "0", "-v", root+":/location", "--entrypoint", "mkdir", pl.Tools, "-p", "/location/"+g.Directory(volume))
	if code != 0 {
		return models.Refused{Msg: fmt.Sprintf("couldn't make %s's directory on %s: %s", g.Volume(volume), l.Name, strings.TrimSpace(out))}
	}
	return nil
}

func (pl Placement) run(ctx context.Context, args ...string) (int, string) {
	r := pl.Docker.Run(ctx, args, dockercmd.Opts{Timeout: 2 * time.Minute})
	if r.OK {
		return 0, r.Output
	}
	if r.Code == 0 {
		return -1, r.Output
	}
	return r.Code, r.Output
}
