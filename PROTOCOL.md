# OCPP protocol introduction

For readers who do not know OCPP yet. It explains the words and the shape of
the protocol that the other documents of `go-ocpp` assume. It does not
replace the OCPP specifications.

## What it is

OCPP, the Open Charge Point Protocol, connects a charging station for
electric vehicles to the system of its operator. The operator can use
stations of any vendor and change the system without changing the stations.
The Open Charge Alliance (OCA) publishes it.

| Version | Where you meet it |
|---|---|
| 1.6 | most stations in the field |
| 2.0.1 | newer stations; a new message set, also published as IEC 63584 |
| 2.1 | extends 2.0.1, among others with feeding energy back to the grid |

Version 2.0.1 is not compatible with 1.6: the messages have other names and
fields. The protocol between the car and the station is a different one, such
as ISO 15118.

`go-ocpp` implements both sides of the three versions;
[LIMITATIONS.md](LIMITATIONS.md) lists what it does not do.

## Roles and data model

The **charging station** connects to the **CSMS**, the charging station
management system. In 1.6 they are called charge point and central system.

The station opens the connection, and it stays open. After that both sides
send requests: the station reports, the CSMS commands.

| Station to CSMS | CSMS to station |
|---|---|
| BootNotification: here I am | RequestStartTransaction, in 1.6 RemoteStartTransaction |
| Authorize: may this card charge? | SetChargingProfile: limit the power |
| TransactionEvent, in 1.6 StartTransaction, MeterValues, StopTransaction | Reset, UnlockConnector, UpdateFirmware |

In 2.x a station has one or more **EVSEs**, each able to charge one car, with
one or more **connectors**. Version 1.6 knows only connectors. A
**transaction** is one charging session. Settings are **variables** of
**components** in 2.x, and a flat list of configuration keys in 1.6.

## On the wire

```text
TCP
  └─ TLS (security profiles 2 and 3)
       └─ WebSocket     subprotocol ocpp1.6, ocpp2.0.1 or ocpp2.1
            └─ OCPP-J        a JSON array for each message
```

| Message | Form |
|---|---|
| CALL | `[2, "id", "Action", {payload}]` |
| CALLRESULT | `[3, "id", {payload}]` |
| CALLERROR | `[4, "id", "code", "description", {details}]` |

OCPP 2.1 adds two: an error in answer to a CALLRESULT, and SEND, a message
that gets no answer.

| Layer | Role | Package |
|---|---|---|
| Frames | the JSON arrays | `ocppj` |
| Messages | types and validation per version | `ocpp16`, `ocpp201`, `ocpp21` |
| Roles | station and CSMS | `client`, `server` |

The station names itself in the address it connects to, such as
`wss://csms.example.com/ocpp/CS001`. Each side has at most one CALL waiting
for its answer.

## A typical exchange

OCPP 2.0.1, from power-up to the end of a session:

```mermaid
sequenceDiagram
    participant S as Charging station
    participant C as CSMS
    S->>C: BootNotification (vendor, model)
    C-->>S: Accepted, the time, heartbeat interval
    S->>C: StatusNotification (connector available)
    S->>C: Authorize (card)
    C-->>S: Accepted
    S->>C: TransactionEvent: started
    C-->>S: ok
    S->>C: TransactionEvent: updated (meter values)
    C-->>S: ok
    C->>S: SetChargingProfile (at most 16 A)
    S-->>C: Accepted
    S->>C: TransactionEvent: ended
    C-->>S: ok
```

Until the CSMS accepts the BootNotification, the station sends nothing else
on its own. When the connection is lost during a session, the station keeps
the transaction messages and sends them later.

## Terms

| Term | Meaning |
|---|---|
| CSMS | the operator's system; "central system" in 1.6 |
| EVSE | the part of a station that charges one car at a time |
| Connector | a socket or a cable with a plug |
| idToken, idTag | what identifies the driver: a card, an app |
| Transaction | one charging session |
| Charging profile | a limit on current or power over time |
| Device model | components and variables that describe a 2.x station |
| CPO | charge point operator |
| Smart charging | controlling the power of many stations |
| Offline | a station without a connection, which may still charge known cards |

## Security

OCPP defines three **security profiles**: 1 is a password over an
unencrypted connection, 2 a password over TLS, and 3 certificates on both
sides. Profile 0 is a common name for none at all. Profile 1 protects little
outside a closed network or a VPN. In 1.6 the profiles come from a separate
document, the security whitepaper. [SECURITY.md](SECURITY.md) has the
settings of this library.

## What to read next

- [README.md](README.md): install and quick start
- [API_CLIENT.md](API_CLIENT.md) and [API_SERVER.md](API_SERVER.md): the two roles
- [LIMITATIONS.md](LIMITATIONS.md): what is not implemented
- the specifications, free from the [Open Charge Alliance](https://openchargealliance.org/)
