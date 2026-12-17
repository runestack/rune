package registryauth

import "testing"

func TestInferAuthFields(t *testing.T) {
	cases := []struct {
		name     string
		data     map[string]string
		wantOK   bool
		wantType string
	}{
		{"dockerconfigjson", map[string]string{".dockerconfigjson": "{}"}, true, "dockerconfigjson"},
		{"token", map[string]string{"token": "t"}, true, "token"},
		{"tok", map[string]string{"tok": "t"}, true, "token"},
		{"basic username/password", map[string]string{"username": "u", "password": "p"}, true, "basic"},
		{"basic user/pass", map[string]string{"user": "u", "pass": "p"}, true, "basic"},
		{"ecr keys", map[string]string{"awsAccessKeyId": "AK"}, true, "ecr"},
		{"empty", map[string]string{}, false, ""},
		{"username only, no password", map[string]string{"username": "u"}, false, ""},
		{"unrecognized keys", map[string]string{"foo": "bar"}, false, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fields, ok := InferAuthFields(c.data)
			if ok != c.wantOK {
				t.Fatalf("ok = %v, want %v", ok, c.wantOK)
			}
			if ok && fields["type"] != c.wantType {
				t.Fatalf("type = %v, want %v", fields["type"], c.wantType)
			}
			if !ok && fields != nil {
				t.Fatalf("expected nil fields when not resolvable, got %v", fields)
			}
		})
	}
}
