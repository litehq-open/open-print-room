package main

import (
	"bytes"
	"encoding/xml"
	"strconv"
	"strings"
)

// printServiceLog is the Windows event log channel that carries event 307.
const printServiceLog = "Microsoft-Windows-PrintService/Operational"

type eventDataField struct {
	Name  string `xml:"Name,attr"`
	Value string `xml:",chardata"`
}

type event307XML struct {
	System struct {
		EventID int `xml:"EventID"`
	} `xml:"System"`
	EventData struct {
		Data []eventDataField `xml:"Data"`
	} `xml:"EventData"`
}

type eventsXML struct {
	Events []event307XML `xml:"Event"`
}

// parseEvent307XML finds the newest event 307 for docName in wevtutil XML and
// returns its page count. ok is false when the XML cannot be read, no matching
// event is present, or the event carries no readable page count. It never
// guesses.
func parseEvent307XML(data []byte, docName string) (int, bool) {
	data = bytes.TrimSpace(bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF}))
	if len(data) == 0 || docName == "" {
		return 0, false
	}

	var envelope eventsXML
	if err := xml.Unmarshal(data, &envelope); err != nil {
		return 0, false
	}
	events := envelope.Events
	if len(events) == 0 {
		var single event307XML
		if err := xml.Unmarshal(data, &single); err != nil {
			return 0, false
		}
		events = []event307XML{single}
	}

	for _, ev := range events {
		if ev.System.EventID != 307 {
			continue
		}
		if !eventMatchesDocument(ev, docName) {
			continue
		}
		if pages, ok := eventPageCount(ev); ok {
			return pages, true
		}
	}
	return 0, false
}

func eventMatchesDocument(ev event307XML, docName string) bool {
	for _, field := range ev.EventData.Data {
		switch strings.ToLower(strings.TrimSpace(field.Name)) {
		case "jobname", "document", "documentname":
			if strings.TrimSpace(field.Value) == docName {
				return true
			}
		}
	}
	return false
}

func eventPageCount(ev event307XML) (int, bool) {
	for _, want := range []string{"pages", "pagesprinted", "pagecount"} {
		for _, field := range ev.EventData.Data {
			if strings.ToLower(strings.TrimSpace(field.Name)) != want {
				continue
			}
			n, err := strconv.Atoi(strings.TrimSpace(field.Value))
			if err == nil && n >= 0 {
				return n, true
			}
		}
	}
	return 0, false
}
