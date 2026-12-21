package credential

import (
	"context"
	"os"
	"strings"

	"github.com/godbus/dbus/v5"
)

const secretDestination = "org.freedesktop.secrets"

type linuxSystem struct{}

func NewSystem() System         { return linuxSystem{} }
func (linuxSystem) EndStartup() {}

type secretServiceValue struct {
	Session     dbus.ObjectPath
	Parameters  []byte
	Value       []byte
	ContentType string
}

func (linuxSystem) Get(ctx context.Context, account string) ([]byte, error) {
	return linuxKeyring(ctx, "get", account, nil)
}

func (linuxSystem) Put(ctx context.Context, account string, data []byte) error {
	_, err := linuxKeyring(ctx, "put", account, data)
	return err
}

func (linuxSystem) Delete(ctx context.Context, account string) error {
	_, err := linuxKeyring(ctx, "delete", account, nil)
	return err
}

func linuxKeyring(ctx context.Context, operation, account string, data []byte) ([]byte, error) {
	if err := validSystemInput(ctx, account, data); err != nil {
		return nil, err
	}
	// Require an existing local user bus. Do not autolaunch a session or send
	// secrets to a TCP transport configured through an inherited address.
	address := os.Getenv("DBUS_SESSION_BUS_ADDRESS")
	if !strings.HasPrefix(address, "unix:") || strings.Contains(address, ";") {
		return nil, ErrUnavailable
	}
	conn, err := dbus.Connect(address, dbus.WithContext(ctx))
	if err != nil {
		return nil, ErrUnavailable
	}
	defer conn.Close()
	obj := func(path dbus.ObjectPath) dbus.BusObject {
		return conn.Object(secretDestination, path)
	}
	service := obj("/org/freedesktop/secrets")
	var collectionPath dbus.ObjectPath
	if err := service.CallWithContext(ctx, secretDestination+".Service.ReadAlias", 0, "default").Store(&collectionPath); err != nil || collectionPath == "/" {
		return nil, ErrUnavailable
	}
	collection := obj(collectionPath)
	var collectionLocked bool
	if err := collection.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0,
		secretDestination+".Collection", "Locked").Store(&collectionLocked); err != nil || collectionLocked {
		return nil, ErrUnavailable
	}
	attrs := map[string]string{"service": systemService, "account": account}
	var matches []dbus.ObjectPath
	if err := collection.CallWithContext(ctx, secretDestination+".Collection.SearchItems", 0, attrs).Store(&matches); err != nil || len(matches) > 1 {
		return nil, ErrUnavailable
	}
	var item dbus.BusObject
	if len(matches) == 1 {
		item = obj(matches[0])
		var locked bool
		if err := item.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0,
			secretDestination+".Item", "Locked").Store(&locked); err != nil || locked {
			return nil, ErrUnavailable
		}
	} else if operation != "put" {
		return nil, ErrNotFound
	}
	if operation == "delete" {
		var prompt dbus.ObjectPath
		if err := item.CallWithContext(ctx, secretDestination+".Item.Delete", 0).Store(&prompt); err != nil || prompt != "/" {
			return nil, ErrUnavailable
		}
		return nil, nil
	}
	var negotiated dbus.Variant
	var session dbus.ObjectPath
	if err := service.CallWithContext(ctx, secretDestination+".Service.OpenSession", 0, "plain", dbus.MakeVariant("")).Store(&negotiated, &session); err != nil || session == "/" {
		return nil, ErrUnavailable
	}
	// Closing our private D-Bus connection also ends its Secret Service session.
	if operation == "get" {
		var value secretServiceValue
		if err := item.CallWithContext(ctx, secretDestination+".Item.GetSecret", 0, session).Store(&value); err != nil ||
			value.Session != session || len(value.Parameters) != 0 || validSystemInput(ctx, account, value.Value) != nil {
			return nil, ErrUnavailable
		}
		return value.Value, nil
	}
	value := secretServiceValue{Session: session, Parameters: []byte{}, Value: data, ContentType: "text/plain"}
	if item != nil {
		if err := item.CallWithContext(ctx, secretDestination+".Item.SetSecret", 0, value).Err; err != nil {
			return nil, ErrUnavailable
		}
		return nil, nil
	}
	properties := map[string]dbus.Variant{
		secretDestination + ".Item.Label":      dbus.MakeVariant(systemService),
		secretDestination + ".Item.Attributes": dbus.MakeVariant(attrs),
	}
	var created, prompt dbus.ObjectPath
	if err := collection.CallWithContext(ctx, secretDestination+".Collection.CreateItem", 0, properties, value, true).Store(&created, &prompt); err != nil || created == "/" || prompt != "/" {
		return nil, ErrUnavailable
	}
	return nil, nil
}
