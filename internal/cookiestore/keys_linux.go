//go:build linux

package cookiestore

import (
	"context"
	"fmt"

	dbus "github.com/godbus/dbus/v5"
	ss "github.com/zalando/go-keyring/secret_service"
)

// linuxKeyringPassword reads the browser's "Safe Storage" password from the
// Secret Service (GNOME Keyring, KeePassXC, …) over the session D-Bus.
// The browser stores it under the schema chrome_libsecret_os_crypt_password_v2
// with the attribute application=<brand> and finds it by that attribute. go-keyring's own Get searches by
// service/username attributes, which do not match, so this calls
// SearchItems directly. KWallet is not supported. Unlocking a locked
// collection may show a prompt; the call gives up when ctx ends.
func linuxKeyringPassword(ctx context.Context, b Brand) ([]byte, error) {
	type res struct {
		pw  []byte
		err error
	}
	ch := make(chan res, 1)
	go func() {
		pw, err := secretServiceLookup(b.Application)
		ch <- res{pw, err}
	}()
	select {
	case r := <-ch:
		return r.pw, r.err
	case <-ctx.Done():
		return nil, fmt.Errorf("%w: the Secret Service did not answer: %v", ErrNoOSStore, ctx.Err())
	}
}

func secretServiceLookup(app string) ([]byte, error) {
	svc, err := ss.NewSecretService()
	if err != nil {
		return nil, fmt.Errorf("%w: no D-Bus session bus (%v)", ErrNoOSStore, err)
	}
	session, err := svc.OpenSession()
	if err != nil {
		return nil, fmt.Errorf("%w: no Secret Service (%v)", ErrNoOSStore, err)
	}
	defer svc.Close(session)
	// The browser searches its items by the application attribute alone.
	service := svc.Conn.Object("org.freedesktop.secrets", "/org/freedesktop/secrets")
	var unlocked, locked []dbus.ObjectPath
	attrs := map[string]string{"application": app}
	if err := service.Call("org.freedesktop.Secret.Service.SearchItems", 0, attrs).Store(&unlocked, &locked); err != nil {
		return nil, fmt.Errorf("%w: Secret Service search failed (%v)", ErrNoOSStore, err)
	}
	items := unlocked
	if len(items) == 0 && len(locked) > 0 {
		for _, it := range locked {
			_ = svc.Unlock(it)
		}
		items = locked
	}
	for _, it := range items {
		sec, err := svc.GetSecret(it, session.Path())
		if err == nil && sec != nil && len(sec.Value) > 0 {
			return sec.Value, nil
		}
	}
	return nil, fmt.Errorf("%w: no %q Safe Storage item in the Secret Service", ErrNoOSStore, app)
}

func macKeychainPassword(context.Context, Brand) ([]byte, error) {
	return nil, fmt.Errorf("%w: the Keychain exists only on macOS", ErrNoOSStore)
}
