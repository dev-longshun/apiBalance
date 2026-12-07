package server

import (
	"fmt"
	"io/fs"
	"log"
	"net/http"

	"github.com/gin-contrib/cors"
	"github.com/gin-gonic/gin"

	"upstream-balance/internal/config"
	"upstream-balance/internal/store"
)

type Server struct {
	engine *gin.Engine
	cfg    *config.Config
	db     *store.DB

	Sites      *store.SiteStore
	Thresholds *store.ThresholdStore
	Settings   *store.SettingStore
}

func New(cfg *config.Config, db *store.DB) *Server {
	gin.SetMode(gin.ReleaseMode)
	engine := gin.New()
	// 真实客户端 IP 只认可信反代（宿主 nginx / Caddy）写入的 X-Real-IP，
	// 不读客户端可伪造的 X-Forwarded-For；直连时用 TCP 对端地址。
	trusted := cfg.Server.TrustedProxies
	if len(trusted) == 0 {
		trusted = []string{"127.0.0.1/32", "::1/128", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"}
	}
	if err := engine.SetTrustedProxies(trusted); err != nil {
		log.Fatalf("invalid server.trusted_proxies: %v", err)
	}
	engine.RemoteIPHeaders = []string{"X-Real-IP"}
	engine.Use(gin.Recovery())
	engine.Use(cors.Default())

	s := &Server{
		engine:     engine,
		cfg:        cfg,
		db:         db,
		Sites:      store.NewSiteStore(db),
		Thresholds: store.NewThresholdStore(db),
		Settings:   store.NewSettingStore(db),
	}

	return s
}

func (s *Server) RegisterAPI(register func(api *gin.RouterGroup)) {
	api := s.engine.Group("/api")
	register(api)
}

func (s *Server) ServeStaticFS(webFS fs.FS) {
	s.engine.NoRoute(gin.WrapH(http.FileServer(http.FS(webFS))))
}

func (s *Server) Run() error {
	addr := fmt.Sprintf(":%d", s.cfg.Server.Port)
	return s.engine.Run(addr)
}

func (s *Server) Handler() http.Handler {
	return s.engine
}
