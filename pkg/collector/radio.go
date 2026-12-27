package collector

import (
	"fmt"

	"github.com/charlie-haley/omada_exporter/pkg/api"
	"github.com/prometheus/client_golang/prometheus"
	log "github.com/rs/zerolog/log"
)

// radioCollector collects metrics for each radio of each access point.
type radioCollector struct {
	enabled      *prometheus.Desc
	channel      *prometheus.Desc
	channelWidth *prometheus.Desc
	txPower      *prometheus.Desc
	txUtil       *prometheus.Desc
	rxUtil       *prometheus.Desc
	interference *prometheus.Desc
	traffic      []radioCounter
	client       *api.Client
}

// radioCounter is a counter from the radio's traffic statistics.
type radioCounter struct {
	desc  *prometheus.Desc
	value func(*api.RadioTraffic) float64
}

func (c *radioCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.enabled
	ch <- c.channel
	ch <- c.channelWidth
	ch <- c.txPower
	ch <- c.txUtil
	ch <- c.rxUtil
	ch <- c.interference
	for _, t := range c.traffic {
		ch <- t.desc
	}
}

func (c *radioCollector) Collect(ch chan<- prometheus.Metric) {
	devices, err := c.client.GetDevices()
	if err != nil {
		log.Error().Err(err).Msg("Failed to get devices")
		return
	}
	for _, device := range devices {
		if device.Type != "ap" {
			continue
		}
		ap, err := c.client.GetAccessPoint(device.Mac)
		if err != nil {
			log.Error().Err(err).Str("device", device.Name).Msg("Failed to get access point")
			continue
		}
		for _, r := range []struct {
			radio, band string
			status      *api.RadioStatus
			traffic     *api.RadioTraffic
		}{
			{"2g", "2.4GHz", ap.Status2g, ap.Traffic2g},
			{"5g", "5GHz", ap.Status5g, ap.Traffic5g},
			{"5g2", "5GHz", ap.Status5g2, ap.Traffic5g2},
			{"6g", "6GHz", ap.Status6g, ap.Traffic6g},
		} {
			if r.status == nil {
				continue
			}
			labels := []string{device.Name, device.Mac, r.radio, r.band, c.client.Config.Site, c.client.SiteId}
			gauge := func(desc *prometheus.Desc, value float64) {
				ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, value, labels...)
			}

			channel, ok := leadingNumber(r.status.Channel)
			if !ok {
				// The radio is off, so the rest is meaningless.
				gauge(c.enabled, 0)
				continue
			}
			gauge(c.enabled, 1)
			gauge(c.channel, channel)
			if width, ok := leadingNumber(r.status.Bandwidth); ok {
				gauge(c.channelWidth, width)
			}
			gauge(c.txPower, r.status.TxPower)
			gauge(c.txUtil, r.status.TxUtil)
			gauge(c.rxUtil, r.status.RxUtil)
			gauge(c.interference, r.status.InterUtil)
			if r.traffic == nil {
				continue
			}
			for _, t := range c.traffic {
				ch <- prometheus.MustNewConstMetric(t.desc, prometheus.CounterValue, t.value(r.traffic), labels...)
			}
		}
	}
}

// leadingNumber returns the number at the start of a string like
// "149 / 5745MHz" or "80MHz".
func leadingNumber(s string) (float64, bool) {
	var n int
	if _, err := fmt.Sscanf(s, "%d", &n); err != nil {
		return 0, false
	}
	return float64(n), true
}

func NewRadioCollector(c *api.Client) *radioCollector {
	labels := []string{"device", "mac", "radio", "band", "site", "site_id"}
	desc := func(name, help string) *prometheus.Desc {
		return prometheus.NewDesc("omada_radio_"+name, help, labels, nil)
	}

	return &radioCollector{
		enabled:      desc("enabled", "A boolean on whether the radio is on."),
		channel:      desc("channel", "The radio's primary channel number."),
		channelWidth: desc("channel_width_mhz", "The width of the radio's channel in MHz."),
		txPower:      desc("tx_power_dbm", "The radio's transmit power in dBm."),
		txUtil:       desc("tx_utilization_percentage", "Percentage of time that the radio spends sending."),
		rxUtil:       desc("rx_utilization_percentage", "Percentage of time that the radio spends receiving."),
		interference: desc("interference_percentage", "Percentage of time that the channel is in use by other networks or interference."),
		traffic: []radioCounter{
			{desc("rx_bytes_total", "Bytes received by the radio."), func(t *api.RadioTraffic) float64 { return t.RxBytes }},
			{desc("tx_bytes_total", "Bytes sent by the radio."), func(t *api.RadioTraffic) float64 { return t.TxBytes }},
			{desc("rx_packets_total", "Packets received by the radio."), func(t *api.RadioTraffic) float64 { return t.RxPackets }},
			{desc("tx_packets_total", "Packets sent by the radio."), func(t *api.RadioTraffic) float64 { return t.TxPackets }},
			{desc("rx_dropped_total", "Received packets that the radio dropped."), func(t *api.RadioTraffic) float64 { return t.RxDropped }},
			{desc("tx_dropped_total", "Packets that the radio dropped instead of sending."), func(t *api.RadioTraffic) float64 { return t.TxDropped }},
			{desc("rx_errors_total", "Packets received with errors."), func(t *api.RadioTraffic) float64 { return t.RxErrors }},
			{desc("tx_errors_total", "Packets that the radio failed to send."), func(t *api.RadioTraffic) float64 { return t.TxErrors }},
			{desc("rx_retries_total", "Packets received that were retries."), func(t *api.RadioTraffic) float64 { return t.RxRetries }},
			{desc("tx_retries_total", "Packets that the radio had to send again."), func(t *api.RadioTraffic) float64 { return t.TxRetries }},
		},
		client: c,
	}
}
