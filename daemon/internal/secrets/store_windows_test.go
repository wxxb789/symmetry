package secrets_test

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/wxxb789/symmetry/daemon/internal/secrets"
)

func TestDefaultStorePersistsInCredentialManager(t *testing.T) {
	t.Parallel()
	key := secrets.Ref("https://test.invalid", uuid.NewString())
	t.Cleanup(func() {
		if err := secrets.Default().Delete(context.Background(), key); err != nil {
			t.Errorf("cleanup: %v", err)
		}
	})
	assertStoreLifecycle(t, key, secrets.Default)
}
