package _115_open

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"sync/atomic"
	"testing"

	sdk "github.com/OpenListTeam/115-sdk-go"
	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

var tokenRefreshRowSeq atomic.Int64

func newTokenRefreshTestDriver(t *testing.T, accessToken, refreshToken string) *Open115 {
	t.Helper()
	seq := tokenRefreshRowSeq.Add(1)
	database, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:open115-token-refresh-%d?mode=memory&cache=shared", seq)), &gorm.Config{})
	if err != nil {
		t.Fatalf("open test database: %v", err)
	}
	conf.Conf = conf.DefaultConfig(t.TempDir())
	db.Init(database)

	addition, err := json.Marshal(Addition{AccessToken: accessToken, RefreshToken: refreshToken})
	if err != nil {
		t.Fatalf("marshal addition: %v", err)
	}
	row := &model.Storage{
		Driver:    "115 Open",
		MountPath: fmt.Sprintf("/115open-refresh-test-%d", seq),
		Addition:  string(addition),
	}
	if err := db.CreateStorage(row); err != nil {
		t.Fatalf("create storage row: %v", err)
	}
	d := &Open115{Storage: *row}
	d.Addition.AccessToken = accessToken
	d.Addition.RefreshToken = refreshToken
	d.client = sdk.New(sdk.WithAccessToken(accessToken), sdk.WithRefreshToken(refreshToken))
	d.client.SetOnRefreshToken(d.onTokenRefreshed)
	return d
}

func persistedTokenAddition(t *testing.T, id uint) Addition {
	t.Helper()
	st, err := db.GetStorageById(id)
	if err != nil {
		t.Fatalf("read storage back: %v", err)
	}
	var a Addition
	if err := json.Unmarshal([]byte(st.Addition), &a); err != nil {
		t.Fatalf("decode persisted addition %q: %v", st.Addition, err)
	}
	return a
}

func sdkClientField(t *testing.T, c *sdk.Client, name string) string {
	t.Helper()
	v := reflect.ValueOf(c).Elem().FieldByName(name)
	if !v.IsValid() {
		t.Fatalf("field %s not found on sdk.Client", name)
	}
	return v.String()
}

func TestOnTokenRefreshedKeepsLastRefreshTokenWhenResponseOmitsIt(t *testing.T) {
	d := newTokenRefreshTestDriver(t, "old-access", "old-refresh")

	// Simulate SDK state after a refresh response omitting refresh_token.
	d.client.SetAccessToken("new-access")
	d.client.SetRefreshToken("")

	d.onTokenRefreshed("new-access", "")

	if d.Addition.AccessToken != "new-access" {
		t.Fatalf("Addition.AccessToken = %q, want %q", d.Addition.AccessToken, "new-access")
	}
	if d.Addition.RefreshToken != "old-refresh" {
		t.Fatalf("Addition.RefreshToken = %q, want %q", d.Addition.RefreshToken, "old-refresh")
	}
	if got := sdkClientField(t, d.client, "refreshToken"); got != "old-refresh" {
		t.Fatalf("client refreshToken = %q, want %q", got, "old-refresh")
	}
	saved := persistedTokenAddition(t, d.Storage.ID)
	if saved.AccessToken != "new-access" || saved.RefreshToken != "old-refresh" {
		t.Fatalf("persisted addition = %+v, want access=new-access refresh=old-refresh", saved)
	}
}

func TestOnTokenRefreshedPersistsNormalRotation(t *testing.T) {
	d := newTokenRefreshTestDriver(t, "old-access", "old-refresh")

	d.client.SetAccessToken("next-access")
	d.client.SetRefreshToken("next-refresh")
	d.onTokenRefreshed("next-access", "next-refresh")

	saved := persistedTokenAddition(t, d.Storage.ID)
	if saved.AccessToken != "next-access" || saved.RefreshToken != "next-refresh" {
		t.Fatalf("persisted addition = %+v, want next-access/next-refresh", saved)
	}
	if got := sdkClientField(t, d.client, "refreshToken"); got != "next-refresh" {
		t.Fatalf("client refreshToken = %q, want %q", got, "next-refresh")
	}
}

func TestOpen115InitRequiresToken(t *testing.T) {
	d := &Open115{}
	if err := d.Init(context.Background()); err == nil {
		t.Fatal("expected error when both access_token and refresh_token are empty")
	}
}
