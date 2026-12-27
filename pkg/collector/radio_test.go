package collector

import (
	"strings"
	"testing"

	"github.com/charlie-haley/omada_exporter/pkg/api"
	"github.com/charlie-haley/omada_exporter/pkg/config"
)

func TestRadios(t *testing.T) {
	server := fakeController(t, "",
		[2]string{"/devices", `{"errorCode":0,"result":[
			{"type":"gateway","name":"gateway","mac":"00"},
			{"type":"ap","name":"broken","mac":"01"},
			{"type":"ap","name":"upstairs","mac":"02"}]}`},
		[2]string{"/eaps/01", `{"errorCode":-1,"msg":"General error."}`},
		[2]string{"/eaps/02", `{"errorCode":0,"result":{
			"wp2g":{"actualChannel":"N/A","bandWidth":"40MHz","txPower":0,"txUtil":0,"rxUtil":0,"interUtil":0},
			"radioTraffic2g":{"rxPkts":0,"txPkts":0},
			"wp5g":{"actualChannel":"149 / 5745MHz","bandWidth":"80MHz","txPower":16,"txUtil":5,"rxUtil":2,"interUtil":1},
			"radioTraffic5g":{"rx":11,"tx":12,"rxPkts":13,"txPkts":14,"rxDropPkts":15,"txDropPkts":16,
				"rxErrPkts":17,"txErrPkts":18,"rxRetryPkts":19,"txRetryPkts":20},
			"wp6g":{"actualChannel":"5   / 5975MHz","bandWidth":"320MHz","txPower":21,"txUtil":0,"rxUtil":0,"interUtil":3}}}`})
	client, err := api.Configure(&config.Config{Host: server.URL, Site: "Test", Timeout: 5})
	if err != nil {
		t.Fatal(err)
	}

	var got []string
	for _, line := range strings.Split(scrape(t, NewRadioCollector(client)), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.Replace(line, `,mac="02"`, "", 1)
		line = strings.Replace(line, `,site="Test",site_id="site"`, "", 1)
		got = append(got, line)
	}
	const (
		radio2g = `{band="2.4GHz",device="upstairs",radio="2g"} `
		radio5g = `{band="5GHz",device="upstairs",radio="5g"} `
		radio6g = `{band="6GHz",device="upstairs",radio="6g"} `
	)
	want := []string{
		"omada_radio_channel" + radio5g + "149",
		"omada_radio_channel" + radio6g + "5",
		"omada_radio_channel_width_mhz" + radio5g + "80",
		"omada_radio_channel_width_mhz" + radio6g + "320",
		"omada_radio_enabled" + radio2g + "0",
		"omada_radio_enabled" + radio5g + "1",
		"omada_radio_enabled" + radio6g + "1",
		"omada_radio_interference_percentage" + radio5g + "1",
		"omada_radio_interference_percentage" + radio6g + "3",
		"omada_radio_rx_bytes_total" + radio5g + "11",
		"omada_radio_rx_dropped_total" + radio5g + "15",
		"omada_radio_rx_errors_total" + radio5g + "17",
		"omada_radio_rx_packets_total" + radio5g + "13",
		"omada_radio_rx_retries_total" + radio5g + "19",
		"omada_radio_rx_utilization_percentage" + radio5g + "2",
		"omada_radio_rx_utilization_percentage" + radio6g + "0",
		"omada_radio_tx_bytes_total" + radio5g + "12",
		"omada_radio_tx_dropped_total" + radio5g + "16",
		"omada_radio_tx_errors_total" + radio5g + "18",
		"omada_radio_tx_packets_total" + radio5g + "14",
		"omada_radio_tx_power_dbm" + radio5g + "16",
		"omada_radio_tx_power_dbm" + radio6g + "21",
		"omada_radio_tx_retries_total" + radio5g + "20",
		"omada_radio_tx_utilization_percentage" + radio5g + "5",
		"omada_radio_tx_utilization_percentage" + radio6g + "0",
	}
	if g, w := strings.Join(got, "\n"), strings.Join(want, "\n"); g != w {
		t.Errorf("got:\n%s\nwant:\n%s", g, w)
	}
}
