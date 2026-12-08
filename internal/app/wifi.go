package app

import (
	"context"
	"log/slog"

	"bticino-go-companion/internal/api"
	"bticino-go-companion/internal/config"
	"bticino-go-companion/internal/wifi"
)

// startWiFiKeeper keeps the saved power save choice applied to the intercom's
// Wi-Fi interface and lets the API show and change it. An intercom without a
// Wi-Fi interface gets nothing: no keeper and no entity in Home Assistant.
func startWiFiKeeper(ctx context.Context, configStore *config.Store, server *api.Server, logger *slog.Logger) {
	logger = logger.With("component", "wifi")

	iface, err := wifi.Interface()
	if err != nil {
		logger.Warn("wifi interface lookup failed", "error", err)
		return
	}

	if iface == "" {
		logger.Debug("no wifi interface; power save is not managed")
		return
	}

	keeper := wifi.NewKeeper(wifi.KeeperConfig{
		Interface: iface,
		Driver:    wifi.NewClient(),
		Choice:    func() string { return configStore.Snapshot().System.WiFi.PowerSave },
		Save: func(choice string) error {
			return configStore.Update(func(cfg *config.Config) error {
				cfg.System.WiFi.PowerSave = choice
				return nil
			})
		},
		Changed: server.BroadcastState,
		Logger:  logger,
	})
	server.SetWiFi(keeper)

	go keeper.Run(ctx)
}
