package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gorm.io/gorm"
)

// 保存时目录可能尚未创建。解析已有父目录的链接，避免 /data 的别名绕过检查。
func resolvedPath(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	var tail string
	for {
		real, err := filepath.EvalSymlinks(abs)
		if err == nil {
			return filepath.Join(real, tail), nil
		}
		if !errors.Is(err, fs.ErrNotExist) || filepath.Dir(abs) == abs {
			return "", err
		}
		if _, statErr := os.Lstat(abs); statErr == nil {
			return "", err // 悬空链接
		}
		tail = filepath.Join(filepath.Base(abs), tail)
		abs = filepath.Dir(abs)
	}
}

func validateLocalDir(data, dir string) error {
	if data == "" || dir == "" {
		return errors.New("请指定平台数据目录之外的本地备份目录")
	}
	root, err := resolvedPath(data)
	if err != nil {
		return err
	}
	dest, err := resolvedPath(dir)
	if err != nil {
		return err
	}
	if rel, err := filepath.Rel(root, dest); err == nil && filepath.IsLocal(rel) {
		return errors.New("备份产物不能放在平台数据目录内，请选择独立挂载目录")
	}
	return nil
}

// 校验和归档都以当前连接的主库为准，避免 DSN 别名和 URL 转义造成偏差。
func sqliteFile(db *gorm.DB) (string, error) {
	var main string
	if err := db.Raw("SELECT file FROM pragma_database_list WHERE name = 'main'").Scan(&main).Error; err != nil {
		return "", fmt.Errorf("查询 SQLite 主库: %w", err)
	}
	if main == "" {
		return "", fmt.Errorf("无法定位 SQLite 主库文件")
	}
	return filepath.EvalSymlinks(main)
}

const artifactMarker = "CustosMachina backup v1"

// 两代本地产物均以 UTC 时间结尾。目录、任务、运行历史均可能已经被修改或删除。
var writingName = regexp.MustCompile(`^\.custos-[0-9]+\.part$`)
var archiveName = regexp.MustCompile(`^[a-z0-9_-]+-[0-9]{8}T[0-9]{6}(\.[0-9]{9})?Z\.tar\.gz$`)

// 新产物只读 gzip 头。未标记的旧包还要核实内部布局与 manifest，
// 不能按目录、后缀或文件名把同名业务文件排除掉。
func isBackup(ctx context.Context, path string) (bool, error) {
	if !archiveName.MatchString(filepath.Base(path)) {
		return false, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return false, nil
	}
	defer gz.Close()
	if gz.Comment == artifactMarker {
		return true, nil
	}
	tr := tar.NewReader(gz)
	first, err := tr.Next()
	if err != nil {
		return false, nil
	}
	var typ string
	switch {
	case first.Name == "keyshare.enc":
		typ = TypePlatformSelf
	case strings.HasPrefix(first.Name, "remote/"):
		typ = TypeRemoteDir
	default:
		return false, nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		h, err := tr.Next()
		if err != nil {
			return false, nil
		}
		if h.Name == "manifest.json" {
			var m manifest
			if h.Size > 4096 || json.NewDecoder(tr).Decode(&m) != nil || m.Type != typ || m.CreatedAt == "" {
				return false, nil
			}
			_, err = tr.Next()
			return err == io.EOF, nil
		}
	}
}

func (r *runner) archiveSnapshot(ctx context.Context, tw *tar.Writer, mf *manifest) error {
	db := r.db.WithContext(ctx)
	live, err := sqliteFile(db)
	if err != nil {
		return err
	}
	root, name := filepath.Dir(live), filepath.Base(live)
	if r.job.Storage == StorageLocal {
		dest, err := resolvedPath(r.job.LocalDir)
		if err != nil {
			return err
		}
		if dest == root {
			return errors.New("本地备份目录与平台数据目录重合，请先移出备份产物并修改任务")
		}
	}

	// SQLite 自行读取已提交的 WAL 页面。不能在创建快照失败时回退到复制活库。
	tmp, err := os.MkdirTemp("", "custos-snapshot-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err := validateLocalDir(root, tmp); err != nil {
		return fmt.Errorf("请将 TMPDIR 设置在数据目录之外: %w", err)
	}
	snapshot := filepath.Join(tmp, "snapshot.db")
	snapshotCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if err := r.db.WithContext(snapshotCtx).Exec("VACUUM INTO ?", snapshot).Error; err != nil {
		return fmt.Errorf("生成 SQLite 快照: %w", err)
	}
	if err := archiveFile(tw, snapshot, name); err != nil {
		return err
	}
	mf.HasDB = true
	mf.Entries++
	return filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if d.IsDir() && (rel == "logs" || rel == "backups") {
			return filepath.SkipDir
		}
		switch rel {
		case name, name + "-wal", name + "-shm", name + "-journal":
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		// 旧任务可能仍在同一目录原子写入，临时文件不属于业务数据。
		if writingName.MatchString(d.Name()) {
			return nil
		}
		skip, err := isBackup(ctx, path)
		if err != nil {
			return fmt.Errorf("识别历史归档 %s: %w", rel, err)
		}
		if skip {
			return nil
		}
		if err := archiveFile(tw, path, rel); err != nil {
			return err
		}
		mf.Entries++
		return nil
	})
}

func archiveFile(tw *tar.Writer, path, rel string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	header := &tar.Header{Name: filepath.ToSlash(filepath.Join("data", rel)), Size: info.Size(),
		Mode: int64(info.Mode().Perm()), ModTime: info.ModTime()}
	if err := tw.WriteHeader(header); err != nil {
		return err
	}
	_, err = io.Copy(tw, f)
	return err
}
