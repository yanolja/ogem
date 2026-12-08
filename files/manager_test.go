package files

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func TestNewManager(t *testing.T) {
	logger := zap.NewNop().Sugar()

	t.Run("creates storage directory", func(t *testing.T) {
		tmpDir := t.TempDir()
		storageDir := filepath.Join(tmpDir, "test-storage")

		manager, err := NewManager(storageDir, logger)
		require.NoError(t, err)
		require.NotNil(t, manager)

		info, err := os.Stat(storageDir)
		require.NoError(t, err)
		assert.True(t, info.IsDir())
	})

	t.Run("uses default directory if empty", func(t *testing.T) {
		origDir, err := os.Getwd()
		require.NoError(t, err)

		tmpDir := t.TempDir()
		require.NoError(t, os.Chdir(tmpDir))
		t.Cleanup(func() {
			assert.NoError(t, os.Chdir(origDir))
		})

		manager, err := NewManager("", logger)
		require.NoError(t, err)
		require.NotNil(t, manager)
		assert.Equal(t, "./data/files", manager.storageDir)

		info, err := os.Stat(filepath.Join(tmpDir, "data", "files"))
		require.NoError(t, err)
		assert.True(t, info.IsDir())
	})

	t.Run("fails on invalid directory", func(t *testing.T) {
		tmpFile := filepath.Join(t.TempDir(), "file")
		err := os.WriteFile(tmpFile, []byte("test"), 0600)
		require.NoError(t, err)

		_, err = NewManager(tmpFile, logger)
		assert.Error(t, err)
	})
}

func TestManager_ScopeFailClosedAndTenantIsolation(t *testing.T) {
	logger := zap.NewNop().Sugar()
	manager, err := NewManager(t.TempDir(), logger)
	require.NoError(t, err)

	ctx := context.Background()
	tenantA := OwnerScope("key_tenant_a")
	tenantB := OwnerScope("key_tenant_b")
	admin := AdminScope()
	var zeroScope Scope
	emptyOwner := OwnerScope("")

	t.Run("zero value and empty owner scope fail closed", func(t *testing.T) {
		for _, denied := range []Scope{zeroScope, emptyOwner} {
			_, err := manager.Upload(ctx, denied, "a.jsonl", strings.NewReader("data"), "fine-tune")
			assert.ErrorIs(t, err, ErrAccessDenied)

			_, err = manager.List(ctx, denied)
			assert.ErrorIs(t, err, ErrAccessDenied)

			_, err = manager.Retrieve(ctx, denied, "file-1")
			assert.ErrorIs(t, err, ErrAccessDenied)

			_, err = manager.GetContent(ctx, denied, "file-1")
			assert.ErrorIs(t, err, ErrAccessDenied)

			_, err = manager.Delete(ctx, denied, "file-1")
			assert.ErrorIs(t, err, ErrAccessDenied)
		}
	})

	t.Run("isolates files strictly across virtual keys while allowing admin access", func(t *testing.T) {
		fileA, err := manager.Upload(ctx, tenantA, "a.jsonl", strings.NewReader("secret-a"), "fine-tune")
		require.NoError(t, err)

		fileB, err := manager.Upload(ctx, tenantB, "b.jsonl", strings.NewReader("secret-b"), "fine-tune")
		require.NoError(t, err)

		fileMaster, err := manager.Upload(ctx, admin, "master.jsonl", strings.NewReader("secret-master"), "fine-tune")
		require.NoError(t, err)

		// Tenant A only sees fileA
		listA, err := manager.List(ctx, tenantA)
		require.NoError(t, err)
		require.Len(t, listA.Data, 1)
		assert.Equal(t, fileA.ID, listA.Data[0].ID)

		// Tenant B cannot retrieve, read, checksum, or delete Tenant A's or Master's files
		for _, forbiddenID := range []string{fileA.ID, fileMaster.ID} {
			_, err = manager.Retrieve(ctx, tenantB, forbiddenID)
			assert.ErrorIs(t, err, ErrNotFound)

			_, err = manager.GetContent(ctx, tenantB, forbiddenID)
			assert.ErrorIs(t, err, ErrNotFound)

			_, err = manager.ComputeChecksum(ctx, tenantB, forbiddenID)
			assert.ErrorIs(t, err, ErrNotFound)

			_, err = manager.Delete(ctx, tenantB, forbiddenID)
			assert.ErrorIs(t, err, ErrNotFound)
		}

		// Tenant B can access its own file
		contentB, err := manager.GetContent(ctx, tenantB, fileB.ID)
		require.NoError(t, err)
		assert.Equal(t, "secret-b", string(contentB))

		// Admin sees and can read all 3 files
		listAll, err := manager.List(ctx, admin)
		require.NoError(t, err)
		assert.Len(t, listAll.Data, 3)

		contentA, err := manager.GetContent(ctx, admin, fileA.ID)
		require.NoError(t, err)
		assert.Equal(t, "secret-a", string(contentA))
	})
}

func TestManager_Upload(t *testing.T) {
	logger := zap.NewNop().Sugar()
	manager, err := NewManager(t.TempDir(), logger)
	require.NoError(t, err)
	scope := AdminScope()

	t.Run("uploads file successfully", func(t *testing.T) {
		file, err := manager.Upload(context.Background(), scope, "test.txt", strings.NewReader("test content"), "fine-tune")
		require.NoError(t, err)
		assert.NotEmpty(t, file.ID)
		assert.Equal(t, "test.txt", file.Filename)
		assert.Equal(t, "fine-tune", file.Purpose)
		assert.Equal(t, "uploaded", file.Status)
		assert.Equal(t, int64(12), file.Bytes)
		assert.NotZero(t, file.CreatedAt)
	})

	t.Run("validates purpose", func(t *testing.T) {
		_, err := manager.Upload(context.Background(), scope, "test.txt", strings.NewReader("test"), "invalid")
		assert.ErrorIs(t, err, ErrInvalidPurpose)
	})

	t.Run("accepts valid purposes", func(t *testing.T) {
		for _, purpose := range []string{"fine-tune", "assistants", "batch"} {
			file, err := manager.Upload(context.Background(), scope, "test.txt", strings.NewReader("test"), purpose)
			require.NoError(t, err)
			assert.Equal(t, purpose, file.Purpose)
		}
	})
}

func TestManager_List(t *testing.T) {
	logger := zap.NewNop().Sugar()
	manager, err := NewManager(t.TempDir(), logger)
	require.NoError(t, err)
	scope := AdminScope()

	t.Run("lists empty files", func(t *testing.T) {
		fileList, err := manager.List(context.Background(), scope)
		require.NoError(t, err)
		assert.Equal(t, "list", fileList.Object)
		assert.Empty(t, fileList.Data)
		assert.False(t, fileList.HasMore)
	})

	t.Run("lists uploaded files", func(t *testing.T) {
		file1, err := manager.Upload(context.Background(), scope, "file1.txt", strings.NewReader("content1"), "fine-tune")
		require.NoError(t, err)
		file2, err := manager.Upload(context.Background(), scope, "file2.txt", strings.NewReader("content2"), "assistants")
		require.NoError(t, err)

		fileList, err := manager.List(context.Background(), scope)
		require.NoError(t, err)
		assert.Len(t, fileList.Data, 2)

		fileIDs := []string{fileList.Data[0].ID, fileList.Data[1].ID}
		assert.Contains(t, fileIDs, file1.ID)
		assert.Contains(t, fileIDs, file2.ID)
	})
}

func TestManager_Retrieve(t *testing.T) {
	logger := zap.NewNop().Sugar()
	manager, err := NewManager(t.TempDir(), logger)
	require.NoError(t, err)
	scope := AdminScope()

	t.Run("retrieves existing file", func(t *testing.T) {
		uploaded, err := manager.Upload(context.Background(), scope, "test.txt", strings.NewReader("test content"), "fine-tune")
		require.NoError(t, err)

		retrieved, err := manager.Retrieve(context.Background(), scope, uploaded.ID)
		require.NoError(t, err)
		assert.Equal(t, uploaded.ID, retrieved.ID)
		assert.Equal(t, uploaded.Filename, retrieved.Filename)
		assert.Equal(t, uploaded.Purpose, retrieved.Purpose)
	})

	t.Run("fails on non-existent file", func(t *testing.T) {
		_, err := manager.Retrieve(context.Background(), scope, "non-existent-id")
		assert.ErrorIs(t, err, ErrNotFound)
	})
}

func TestManager_Delete(t *testing.T) {
	logger := zap.NewNop().Sugar()
	tmpDir := t.TempDir()
	manager, err := NewManager(tmpDir, logger)
	require.NoError(t, err)
	scope := AdminScope()

	t.Run("deletes existing file", func(t *testing.T) {
		uploaded, err := manager.Upload(context.Background(), scope, "test.txt", strings.NewReader("test content"), "fine-tune")
		require.NoError(t, err)

		response, err := manager.Delete(context.Background(), scope, uploaded.ID)
		require.NoError(t, err)
		assert.Equal(t, uploaded.ID, response.ID)
		assert.Equal(t, "file", response.Object)
		assert.True(t, response.Deleted)

		_, err = manager.Retrieve(context.Background(), scope, uploaded.ID)
		assert.ErrorIs(t, err, ErrNotFound)

		storagePath := filepath.Join(tmpDir, uploaded.ID)
		_, err = os.Stat(storagePath)
		assert.True(t, os.IsNotExist(err))
	})

	t.Run("fails on non-existent file", func(t *testing.T) {
		_, err := manager.Delete(context.Background(), scope, "non-existent-id")
		assert.ErrorIs(t, err, ErrNotFound)
	})
}

func TestManager_GetContent(t *testing.T) {
	logger := zap.NewNop().Sugar()
	manager, err := NewManager(t.TempDir(), logger)
	require.NoError(t, err)
	scope := AdminScope()

	t.Run("gets file content", func(t *testing.T) {
		expectedContent := "test file content"
		uploaded, err := manager.Upload(context.Background(), scope, "test.txt", strings.NewReader(expectedContent), "fine-tune")
		require.NoError(t, err)

		retrievedContent, err := manager.GetContent(context.Background(), scope, uploaded.ID)
		require.NoError(t, err)
		assert.Equal(t, expectedContent, string(retrievedContent))
	})

	t.Run("fails on non-existent file", func(t *testing.T) {
		_, err := manager.GetContent(context.Background(), scope, "non-existent-id")
		assert.ErrorIs(t, err, ErrNotFound)
	})
}

func TestManager_ComputeChecksum(t *testing.T) {
	logger := zap.NewNop().Sugar()
	manager, err := NewManager(t.TempDir(), logger)
	require.NoError(t, err)
	scope := AdminScope()

	t.Run("computes SHA-256 checksum", func(t *testing.T) {
		uploaded, err := manager.Upload(context.Background(), scope, "test.txt", strings.NewReader("test content"), "fine-tune")
		require.NoError(t, err)

		checksum, err := manager.ComputeChecksum(context.Background(), scope, uploaded.ID)
		require.NoError(t, err)
		assert.Len(t, checksum, 64)

		checksum2, err := manager.ComputeChecksum(context.Background(), scope, uploaded.ID)
		require.NoError(t, err)
		assert.Equal(t, checksum, checksum2)
	})

	t.Run("fails on non-existent file", func(t *testing.T) {
		_, err := manager.ComputeChecksum(context.Background(), scope, "non-existent-id")
		assert.ErrorIs(t, err, ErrNotFound)
	})
}

func TestManager_ConcurrentAccess(t *testing.T) {
	logger := zap.NewNop().Sugar()
	manager, err := NewManager(t.TempDir(), logger)
	require.NoError(t, err)
	scope := AdminScope()

	done := make(chan bool, 10)
	for i := 0; i < 10; i++ {
		go func() {
			_, err := manager.Upload(context.Background(), scope, "concurrent.txt", strings.NewReader("concurrent content"), "fine-tune")
			assert.NoError(t, err)
			done <- true
		}()
	}

	for i := 0; i < 10; i++ {
		<-done
	}

	fileList, err := manager.List(context.Background(), scope)
	require.NoError(t, err)
	assert.Len(t, fileList.Data, 10)
}

func TestManager_DeleteWithMissingPhysicalFile(t *testing.T) {
	logger := zap.NewNop().Sugar()
	tmpDir := t.TempDir()
	manager, err := NewManager(tmpDir, logger)
	require.NoError(t, err)
	scope := AdminScope()

	uploaded, err := manager.Upload(context.Background(), scope, "test.txt", strings.NewReader("test content"), "fine-tune")
	require.NoError(t, err)

	require.NoError(t, os.Remove(filepath.Join(tmpDir, uploaded.ID)))

	response, err := manager.Delete(context.Background(), scope, uploaded.ID)
	require.NoError(t, err)
	assert.True(t, response.Deleted)

	_, err = manager.Retrieve(context.Background(), scope, uploaded.ID)
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestManager_GetContentWithMissingFile(t *testing.T) {
	logger := zap.NewNop().Sugar()
	tmpDir := t.TempDir()
	manager, err := NewManager(tmpDir, logger)
	require.NoError(t, err)
	scope := AdminScope()

	uploaded, err := manager.Upload(context.Background(), scope, "test.txt", strings.NewReader("test content"), "fine-tune")
	require.NoError(t, err)

	require.NoError(t, os.Remove(filepath.Join(tmpDir, uploaded.ID)))

	_, err = manager.GetContent(context.Background(), scope, uploaded.ID)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "failed to read file")
}

func Test_isValidPurpose(t *testing.T) {
	tests := []struct {
		purpose string
		valid   bool
	}{
		{"fine-tune", true},
		{"assistants", true},
		{"batch", true},
		{"invalid", false},
		{"", false},
		{"FINE-TUNE", false},
	}

	for _, tt := range tests {
		t.Run(tt.purpose, func(t *testing.T) {
			assert.Equal(t, tt.valid, isValidPurpose(tt.purpose))
		})
	}
}

func TestManager_RestartPersistenceAndOwnerIsolation(t *testing.T) {
	logger := zap.NewNop().Sugar()
	storageDir := t.TempDir()
	ctx := context.Background()

	tenantA := OwnerScope("key_tenant_a")
	tenantB := OwnerScope("key_tenant_b")
	admin := AdminScope()

	mgr1, err := NewManager(storageDir, logger)
	require.NoError(t, err)

	fileA, err := mgr1.Upload(ctx, tenantA, "alpha.jsonl", strings.NewReader("alpha-payload"), "fine-tune")
	require.NoError(t, err)
	fileB, err := mgr1.Upload(ctx, tenantB, "beta.jsonl", strings.NewReader("beta-payload"), "batch")
	require.NoError(t, err)
	fileAdmin, err := mgr1.Upload(ctx, admin, "admin.jsonl", strings.NewReader("admin-payload"), "assistants")
	require.NoError(t, err)

	// Index file must exist on disk with 0600 permissions.
	indexInfo, err := os.Stat(filepath.Join(storageDir, indexFilename))
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o600), indexInfo.Mode().Perm())

	// Simulate restart with a brand new Manager pointed at the same directory.
	mgr2, err := NewManager(storageDir, logger)
	require.NoError(t, err)

	// Tenant A sees only fileA and can read its content.
	listA, err := mgr2.List(ctx, tenantA)
	require.NoError(t, err)
	require.Len(t, listA.Data, 1)
	assert.Equal(t, fileA.ID, listA.Data[0].ID)
	assert.Equal(t, "alpha.jsonl", listA.Data[0].Filename)

	contentA, err := mgr2.GetContent(ctx, tenantA, fileA.ID)
	require.NoError(t, err)
	assert.Equal(t, "alpha-payload", string(contentA))

	// Tenant isolation strictly survives restart.
	_, err = mgr2.Retrieve(ctx, tenantA, fileB.ID)
	assert.ErrorIs(t, err, ErrNotFound)
	_, err = mgr2.GetContent(ctx, tenantA, fileB.ID)
	assert.ErrorIs(t, err, ErrNotFound)
	_, err = mgr2.GetContent(ctx, tenantA, fileAdmin.ID)
	assert.ErrorIs(t, err, ErrNotFound)
	_, err = mgr2.Delete(ctx, tenantB, fileA.ID)
	assert.ErrorIs(t, err, ErrNotFound)

	// Admin sees all 3 files across restart.
	listAll, err := mgr2.List(ctx, admin)
	require.NoError(t, err)
	assert.Len(t, listAll.Data, 3)

	// Deleting fileB persists across another restart.
	_, err = mgr2.Delete(ctx, tenantB, fileB.ID)
	require.NoError(t, err)

	mgr3, err := NewManager(storageDir, logger)
	require.NoError(t, err)

	_, err = mgr3.Retrieve(ctx, admin, fileB.ID)
	assert.ErrorIs(t, err, ErrNotFound)
	listAfterDelete, err := mgr3.List(ctx, admin)
	require.NoError(t, err)
	assert.Len(t, listAfterDelete.Data, 2)
}

func TestManager_ConcurrentUploadReadDelete(t *testing.T) {
	logger := zap.NewNop().Sugar()
	storageDir := t.TempDir()
	mgr, err := NewManager(storageDir, logger)
	require.NoError(t, err)

	ctx := context.Background()
	tenant := OwnerScope("key_concurrent")

	errCh := make(chan error, 20)
	for i := 0; i < 10; i++ {
		go func() {
			f, err := mgr.Upload(ctx, tenant, "data.jsonl", strings.NewReader("concurrent-bytes"), "batch")
			if err != nil {
				errCh <- err
				return
			}
			if _, err := mgr.GetContent(ctx, tenant, f.ID); err != nil {
				errCh <- err
				return
			}
			if _, err := mgr.List(ctx, tenant); err != nil {
				errCh <- err
				return
			}
			if _, err := mgr.Delete(ctx, tenant, f.ID); err != nil {
				errCh <- err
				return
			}
			errCh <- nil
		}()
	}

	for i := 0; i < 10; i++ {
		require.NoError(t, <-errCh)
	}

	// Reload and confirm all deleted files are gone.
	reloaded, err := NewManager(storageDir, logger)
	require.NoError(t, err)
	list, err := reloaded.List(ctx, tenant)
	require.NoError(t, err)
	assert.Empty(t, list.Data)
}
