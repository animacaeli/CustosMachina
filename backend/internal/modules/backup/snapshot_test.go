package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func newLocalJob(t *testing.T, svc *Service, dir string) *Job {
	t.Helper()
	j, err := svc.CreateJob(t.Context(), SaveJobInput{Name: "snapshot", Type: TypePlatformSelf, Storage: StorageLocal,
		Enabled: true, LocalDir: dir, Passphrase: "fixture-only", RetentionCount: 2})
	if err != nil {
		t.Fatal(err)
	}
	return j
}

func restoredDatabase(t *testing.T, artifact string) *gorm.DB {
	t.Helper()
	f, err := os.Open(artifact)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	dest := filepath.Join(t.TempDir(), "restored.db")
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case hdr.Name == "data/custos.db":
			file, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
			if err != nil {
				t.Fatal(err)
			}
			_, err = io.Copy(file, tr)
			if closeErr := file.Close(); err != nil || closeErr != nil {
				t.Fatal(err, closeErr)
			}
		case strings.HasPrefix(hdr.Name, "data/custos.db-"), strings.HasSuffix(hdr.Name, ".tar.gz"):
			t.Fatalf("unexpected live file or nested backup: %s", hdr.Name)
		}
	}
	db, err := gorm.Open(sqlite.Open("file:"+filepath.ToSlash(dest)+"?mode=ro"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

func TestPlatformBackup_ConcurrentWrites_RestoresCommittedPairs(t *testing.T) {
	for _, mode := range []string{"DELETE", "WAL"} {
		t.Run(mode, func(t *testing.T) {
			// Arrange
			svc, db, dir := testSvc(t)
			var got string
			if err := db.Raw("PRAGMA journal_mode=" + mode).Scan(&got).Error; err != nil || !strings.EqualFold(got, mode) {
				t.Fatal(got, err)
			}
			if err := db.Exec("PRAGMA busy_timeout=5000").Error; err != nil {
				t.Fatal(err)
			}
			if err := db.Exec("CREATE TABLE pairs(id integer primary key, side text, group_id integer)").Error; err != nil {
				t.Fatal(err)
			}
			j := newLocalJob(t, svc, t.TempDir())
			// 模拟迁移前的目录。即使旧目录还在数据树内，旧包也不能再次入包。
			oldDir := filepath.Join(dir, "backups-ext")
			if err := os.MkdirAll(oldDir, 0700); err != nil {
				t.Fatal(err)
			}
			writeLegacyBackup(t, filepath.Join(oldDir, "old-20260101T010203Z.tar.gz"))
			if err := db.Model(j).Update("local_dir", oldDir).Error; err != nil {
				t.Fatal(err)
			}
			writer, err := gorm.Open(sqlite.Open(svc.cfg.Database.DSN), &gorm.Config{})
			if err != nil {
				t.Fatal(err)
			}
			sqlDB, err := writer.DB()
			if err != nil {
				t.Fatal(err)
			}
			sqlDB.SetMaxOpenConns(1)
			defer sqlDB.Close()
			if err := writer.Exec("PRAGMA busy_timeout=5000").Error; err != nil {
				t.Fatal(err)
			}
			stop := make(chan struct{})
			ready := make(chan struct{})
			done := make(chan error, 1)
			go func() {
				for i := 1; ; i++ {
					err := writer.Transaction(func(tx *gorm.DB) error {
						if err := tx.Exec("INSERT INTO pairs(side,group_id) VALUES ('a',?)", i).Error; err != nil {
							return err
						}
						return tx.Exec("INSERT INTO pairs(side,group_id) VALUES ('b',?)", i).Error
					})
					if err != nil {
						done <- err
						return
					}
					if i == 1 {
						close(ready)
					}
					select {
					case <-stop:
						done <- nil
						return
					case <-time.After(time.Millisecond):
					}
				}
			}()
			select {
			case <-ready:
			case err := <-done:
				t.Fatal(err)
			}
			// Act
			run, err := svc.TriggerRun(t.Context(), j.ID)
			close(stop)
			if writeErr := <-done; writeErr != nil {
				t.Fatal(writeErr)
			}
			if err != nil {
				t.Fatal(err)
			}
			restored := restoredDatabase(t, filepath.Join(oldDir, run.Artifact))
			// Assert
			var check string
			if err := restored.Raw("PRAGMA integrity_check").Scan(&check).Error; err != nil || check != "ok" {
				t.Fatal(check, err)
			}
			var groups, broken int
			if err := restored.Raw("SELECT COUNT(DISTINCT group_id) FROM pairs").Scan(&groups).Error; err != nil || groups < 2 {
				t.Fatal(groups, err)
			}
			if err := restored.Raw("SELECT COUNT(*) FROM (SELECT group_id FROM pairs GROUP BY group_id HAVING count(*)<>2)").Scan(&broken).Error; err != nil || broken != 0 {
				t.Fatal(broken, err)
			}
			var saved Job
			if err := restored.First(&saved, j.ID).Error; err != nil {
				t.Fatal(err)
			}
			pass, err := svc.cipher.Decrypt(saved.PassphraseEnc, aadPassphrase)
			if err != nil || pass != "fixture-only" {
				t.Fatal("restored passphrase unavailable")
			}
		})
	}
}

func TestLocalDir_InsideDataOrAlias_Rejected(t *testing.T) {
	// Arrange
	svc, _, root := testSvc(t)
	link := filepath.Join(t.TempDir(), "data-link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{root, filepath.Join(root, "backups-ext"), filepath.Join(link, "missing", "child")} {
		// Act
		_, err := svc.CreateJob(t.Context(), SaveJobInput{Name: "nested", Type: TypePlatformSelf, Storage: StorageLocal, LocalDir: dir, Passphrase: "fixture-only"})
		// Assert
		if err == nil || !strings.Contains(err.Error(), "数据目录") {
			t.Fatalf("expected nested directory rejection: %v", err)
		}
	}
}

func TestStartRun_ConcurrentTriggers_OnlyOneAccepted(t *testing.T) {
	// Arrange
	svc, db, _ := testSvc(t)
	j := newLocalJob(t, svc, t.TempDir())
	checked, resume := make(chan struct{}, 1), make(chan struct{})
	if err := db.Callback().Query().After("gorm:query").Register("test:hold", func(tx *gorm.DB) {
		if tx.Statement.Table == "backup_runs" && strings.Contains(strings.ToLower(tx.Statement.SQL.String()), "count(") {
			checked <- struct{}{}
			<-resume
		}
	}); err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() { _, err := svc.TriggerRun(context.Background(), j.ID); finished <- err }()
	select {
	case <-checked:
	case <-time.After(3 * time.Second):
		close(resume)
		t.Fatal("did not reach check")
	}
	// Act
	results := make(chan error, 2)
	go func() { _, err := svc.TriggerRun(context.Background(), j.ID); results <- err }()
	go func() { _, err := svc.startRun(context.Background(), j, TriggerSchedule, true); results <- err }()
	for range 2 {
		select {
		case err := <-results:
			if !errors.Is(err, ErrRunning) {
				t.Errorf("expected busy: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Error("busy request queued")
		}
	}
	close(resume)
	if err := <-finished; err != nil {
		t.Fatal(err)
	}
	// Assert
	var runs []Run
	if err := db.Find(&runs).Error; err != nil || len(runs) != 1 || runs[0].Status != RunSuccess {
		t.Fatal(len(runs), err)
	}
}

func TestStartRun_CountError_RejectsThenReleases(t *testing.T) {
	// Arrange
	svc, db, _ := testSvc(t)
	j := newLocalJob(t, svc, t.TempDir())
	fail := true
	if err := db.Callback().Query().Before("gorm:query").Register("test:fail", func(tx *gorm.DB) {
		if fail && tx.Statement.Table == "backup_runs" {
			_ = tx.AddError(fmt.Errorf("count unavailable"))
		}
	}); err != nil {
		t.Fatal(err)
	}
	// Act
	run, err := svc.TriggerRun(t.Context(), j.ID)
	// Assert
	if run != nil || err == nil {
		t.Fatal("count failure must block execution")
	}
	fail = false
	if _, err := svc.TriggerRun(t.Context(), j.ID); err != nil {
		t.Fatalf("lock leaked: %v", err)
	}
}

func TestLocalJobs_SamePrefix_IndependentRetention(t *testing.T) {
	svc, _, _ := testSvc(t)
	dir := t.TempDir()
	a, b := newLocalJob(t, svc, dir), newLocalJob(t, svc, dir)
	for range 3 {
		done := make(chan error, 2)
		for _, job := range []*Job{a, b} {
			go func() {
				_, err := svc.TriggerRun(t.Context(), job.ID)
				done <- err
			}()
		}
		for range 2 {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, job := range []*Job{a, b} {
		runs, err := svc.ListRuns(t.Context(), job.ID, 3)
		if err != nil || len(runs) != 3 {
			t.Fatalf("runs=%d, %v", len(runs), err)
		}
		for i, run := range runs {
			_, err := os.Stat(filepath.Join(dir, run.Artifact))
			if (i < 2 && err != nil) || (i == 2 && !os.IsNotExist(err)) {
				t.Fatalf("unexpected retention job=%d artifact=%q err=%v", job.ID, run.Artifact, err)
			}
		}
	}
}

func archiveEntries(t *testing.T, path string) map[string]bool {
	t.Helper()
	f, e := os.Open(path)
	if e != nil {
		t.Fatal(e)
	}
	defer f.Close()
	gz, e := gzip.NewReader(f)
	if e != nil {
		t.Fatal(e)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	names := map[string]bool{}
	for {
		hdr, e := tr.Next()
		if e == io.EOF {
			break
		}
		if e != nil {
			t.Fatal(e)
		}
		names[hdr.Name] = true
	}
	return names
}

func writeLegacyBackup(t *testing.T, path string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	if err := writeTarBytes(tw, "keyshare.enc", []byte("legacy")); err != nil {
		t.Fatal(err)
	}
	if err := writeTarJSON(tw, "manifest.json", manifest{Type: TypePlatformSelf, CreatedAt: timeNowUTC()}); err != nil {
		t.Fatal(err)
	}
	for _, closer := range []io.Closer{tw, gz, f} {
		if err := closer.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSelfBackup_MixedOrRelocatedDirectory_OnlySkipsArtifacts(t *testing.T) {
	// Arrange
	svc, db, data := testSvc(t)
	dir := filepath.Join(data, "assets")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	remote := SaveJobInput{Name: "remote", Type: TypeRemoteDir, ServerID: 1, RemotePath: "/srv/app",
		Storage: StorageLocal, LocalDir: dir, RetentionCount: 3}
	if _, err := svc.CreateJob(t.Context(), remote); err == nil || !strings.Contains(err.Error(), "数据目录") {
		t.Fatalf("允许了混合目录: %v", err)
	}
	// 模拟旧版已存在的混合目录。旧任务从未执行，也不能影响普通文件。
	legacy := Job{Name: remote.Name, Type: remote.Type, Storage: StorageLocal, LocalDir: dir}
	if err := db.Create(&legacy).Error; err != nil {
		t.Fatal(err)
	}
	files := []string{"customer.txt", ".custos-reference.part", "assets.tar.gz", "report-20260101T010203Z.tar.gz"}
	for _, name := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("keep"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	const oldName = "old-20260101T010203Z.tar.gz"
	writeLegacyBackup(t, filepath.Join(dir, oldName))
	out := t.TempDir()
	job := newLocalJob(t, svc, out)
	if err := db.Model(job).Update("local_dir", dir).Error; err != nil {
		t.Fatal(err)
	}
	// Act
	first, err := svc.TriggerRun(t.Context(), job.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.UpdateJob(t.Context(), job.ID, SaveJobInput{Name: job.Name, Type: job.Type,
		Storage: StorageLocal, LocalDir: out, Enabled: true, RetentionCount: 2})
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.DeleteJob(t.Context(), legacy.ID); err != nil {
		t.Fatal(err)
	}
	second, err := svc.TriggerRun(t.Context(), job.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Assert
	for _, path := range []string{filepath.Join(dir, first.Artifact), filepath.Join(out, second.Artifact)} {
		names := archiveEntries(t, path)
		for _, name := range files {
			if !names["data/assets/"+name] {
				t.Errorf("漏备 %s: %v", name, names)
			}
		}
		if names["data/assets/"+oldName] || names["data/assets/"+first.Artifact] {
			t.Errorf("嵌套了旧备份: %v", names)
		}
	}
}
