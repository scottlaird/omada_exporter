package api

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	log "github.com/rs/zerolog/log"
)

// GetAccessPoint gets the details of an access point, including its radios.
func (c *Client) GetAccessPoint(mac string) (*AccessPoint, error) {
	url := fmt.Sprintf("%s/%s/api/v2/sites/%s/eaps/%s", c.Config.Host, c.omadaCID, c.SiteId, mac)
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}

	resp, err := c.makeLoggedInRequest(req)
	if err != nil {
		return nil, err
	}

	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	// This isn't logged, because it includes the WiFi passwords.
	log.Debug().Str("mac", mac).Int("bytes", len(body)).Msg("Received data from eaps endpoint")

	data := accessPointResponse{}
	if err := json.Unmarshal(body, &data); err != nil {
		return nil, err
	}
	if data.ErrorCode != 0 {
		return nil, fmt.Errorf("API error %d: %s", data.ErrorCode, data.Msg)
	}
	return &data.Result, nil
}

type accessPointResponse struct {
	ErrorCode int         `json:"errorCode"`
	Msg       string      `json:"msg"`
	Result    AccessPoint `json:"result"`
}

// AccessPoint has the details of an access point.  The fields for radios
// that it doesn't have are nil.
type AccessPoint struct {
	Status2g   *RadioStatus  `json:"wp2g"`
	Status5g   *RadioStatus  `json:"wp5g"`
	Status5g2  *RadioStatus  `json:"wp5g2"`
	Status6g   *RadioStatus  `json:"wp6g"`
	Traffic2g  *RadioTraffic `json:"radioTraffic2g"`
	Traffic5g  *RadioTraffic `json:"radioTraffic5g"`
	Traffic5g2 *RadioTraffic `json:"radioTraffic5g2"`
	Traffic6g  *RadioTraffic `json:"radioTraffic6g"`
}

type RadioStatus struct {
	// Channel is like "149 / 5745MHz", or "N/A" if the radio is off.
	Channel string `json:"actualChannel"`
	// Bandwidth is like "80MHz".
	Bandwidth string `json:"bandWidth"`
	// TxPower is in dBm.
	TxPower float64 `json:"txPower"`

	// These are the percentages of time that the channel is in use, for
	// sending, for receiving, and by other networks or interference.
	TxUtil    float64 `json:"txUtil"`
	RxUtil    float64 `json:"rxUtil"`
	InterUtil float64 `json:"interUtil"`
}

type RadioTraffic struct {
	RxBytes   float64 `json:"rx"`
	TxBytes   float64 `json:"tx"`
	RxPackets float64 `json:"rxPkts"`
	TxPackets float64 `json:"txPkts"`
	RxDropped float64 `json:"rxDropPkts"`
	TxDropped float64 `json:"txDropPkts"`
	RxErrors  float64 `json:"rxErrPkts"`
	TxErrors  float64 `json:"txErrPkts"`
	RxRetries float64 `json:"rxRetryPkts"`
	TxRetries float64 `json:"txRetryPkts"`
}
