// Package protocol описывает протокол «теплица ↔ центральный сервер».
//
// Пакет не зависит от остального сервера и предназначен для повторного использования
// в backend на Raspberry Pi. Подробное описание — docs/protocol.md.
package protocol

import (
	"encoding/json"
	"errors"
	"fmt"
)

// Version — версия протокола, которую устройство сообщает в hello.
const Version = 1

// Типы сообщений.
const (
	TypeHello         = "hello"          // устройство → сервер
	TypeTelemetry     = "telemetry"      // устройство → сервер
	TypeState         = "state"          // устройство → сервер
	TypeAlarm         = "alarm"          // устройство → сервер
	TypeEvent         = "event"          // устройство → сервер
	TypeCommandResult = "command_result" // устройство → сервер
	TypeAck           = "ack"            // сервер → устройство
	TypeCommand       = "command"        // сервер → устройство
	TypePing          = "ping"           // оба направления
	TypePong          = "pong"           // оба направления
)

// ErrInvalid — сообщение синтаксически или по смыслу некорректно.
// Сервер такое сообщение подтверждает (ack) и отбрасывает: повторная отправка его не исправит.
var ErrInvalid = errors.New("некорректное сообщение")

// Envelope — конверт любого сообщения. Одно сообщение = один текстовый WebSocket-кадр.
type Envelope struct {
	Type    string          `json:"type"`
	Seq     int64           `json:"seq,omitempty"` // > 0 только у сообщений, требующих ack (см. Durable)
	TS      int64           `json:"ts"`            // время отправителя, Unix мс, UTC
	Payload json.RawMessage `json:"payload,omitempty"`
}

// NewEnvelope собирает конверт с сериализованным payload (payload может быть nil).
func NewEnvelope(typ string, seq, ts int64, payload any) (Envelope, error) {
	e := Envelope{Type: typ, Seq: seq, TS: ts}
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return e, err
		}
		e.Payload = b
	}
	return e, nil
}

// Decode разбирает payload в v.
func (e Envelope) Decode(v any) error {
	if len(e.Payload) == 0 {
		return fmt.Errorf("%w: пустой payload у %q", ErrInvalid, e.Type)
	}
	if err := json.Unmarshal(e.Payload, v); err != nil {
		return fmt.Errorf("%w: payload %q: %v", ErrInvalid, e.Type, err)
	}
	return nil
}

// Durable сообщает, что сообщения этого типа нумеруются seq, сохраняются устройством
// до получения ack и досылаются после переподключения.
func Durable(typ string) bool {
	switch typ {
	case TypeTelemetry, TypeState, TypeAlarm, TypeEvent, TypeCommandResult:
		return true
	}
	return false
}

// HelloPayload — первое сообщение устройства после подключения.
type HelloPayload struct {
	UID             string `json:"uid"`
	SWVersion       string `json:"sw_version"`       // версия backend на Pi
	FWVersion       string `json:"fw_version"`       // версия прошивки Arduino
	ProtocolVersion int    `json:"protocol_version"` // см. Version
}

// ChannelState — состояние исполнительного канала.
type ChannelState struct {
	Requested int64 `json:"requested"` // что попросили
	Confirmed int64 `json:"confirmed"` // что теплица подтвердила
}

// StatePayload — режим и состояние всех каналов.
type StatePayload struct {
	Mode     string                  `json:"mode"`
	Channels map[string]ChannelState `json:"channels"`
}

// AlarmPayload — авария возникла (Active=true) или снята (Active=false).
type AlarmPayload struct {
	Code     string `json:"code"`
	Severity string `json:"severity"`
	Active   bool   `json:"active"`
	Message  string `json:"message,omitempty"`
}

// EventPayload — событие журнала (pump_start, door_open, mode_change …).
type EventPayload struct {
	Kind string          `json:"kind"`
	Data json.RawMessage `json:"data,omitempty"`
}

// AckPayload — сервер сохранил все сообщения с seq ≤ UpToSeq.
type AckPayload struct {
	UpToSeq int64 `json:"up_to_seq"`
}

// CommandPayload — команда каналу (Channel + Value) или смена режима (Mode).
type CommandPayload struct {
	CommandID string `json:"command_id"`
	Channel   string `json:"channel,omitempty"`
	Mode      string `json:"mode,omitempty"`
	Value     int64  `json:"value"`
}

// Статусы результата команды.
const (
	ResultApplied  = "APPLIED"
	ResultRejected = "REJECTED"
)

// CommandResultPayload — ответ устройства на команду.
type CommandResultPayload struct {
	CommandID      string `json:"command_id"`
	Status         string `json:"status"` // APPLIED / REJECTED
	Reason         string `json:"reason,omitempty"`
	ConfirmedValue *int64 `json:"confirmed_value,omitempty"`
}
