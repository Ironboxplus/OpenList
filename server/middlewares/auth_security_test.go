package middlewares

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func setupMiddlewareTestDB(t *testing.T) {
	t.Helper()
	prevConf := conf.Conf
	conf.Conf = conf.DefaultConfig(t.TempDir())
	t.Cleanup(func() { conf.Conf = prevConf })
	g, err := gorm.Open(sqlite.Open(fmt.Sprintf("file:mw-sec-%d?mode=memory&cache=shared", time.Now().UnixNano())), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	db.Init(g)
	op.Cache.ClearAll()
	if err := db.CreateUser(&model.User{Username: "admin", Role: model.ADMIN}); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateUser(&model.User{Username: "guest", Role: model.GUEST}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { op.Cache.ClearAll() })
}

// When conf.Token is empty, an unauthenticated request with empty Authorization
// header must NEVER authenticate as Admin.
func TestAuthDoesNotGrantAdminWhenConfigTokenEmpty(t *testing.T) {
	gin.SetMode(gin.TestMode)
	setupMiddlewareTestDB(t)
	op.Cache.SetSetting(conf.Token, &model.SettingItem{Key: conf.Token, Value: ""})

	for _, tc := range []struct {
		name string
		mw   gin.HandlerFunc
	}{
		{"Auth", Auth(true)},
		{"Authn", Authn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := gin.New()
			var gotRole int = -1
			r.GET("/probe", tc.mw, func(c *gin.Context) {
				u := c.Request.Context().Value(conf.UserKey).(*model.User)
				gotRole = u.Role
				c.Status(http.StatusOK)
			})
			req := httptest.NewRequest(http.MethodGet, "/probe", nil)
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if gotRole == model.ADMIN {
				t.Fatalf("%s granted ADMIN role when conf.Token was empty", tc.name)
			}
			if gotRole != model.GUEST {
				t.Fatalf("%s role = %d, want GUEST (%d)", tc.name, gotRole, model.GUEST)
			}
		})
	}
}
