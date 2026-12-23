package registryauth

// InferAuthFields reads a registry secret's data and returns the auth fields a
// [[docker.registries]] entry would carry (type plus the credential keys), and
// whether a usable credential was found. It is the single definition of "what
// makes a registry secret resolvable", shared by startup (which populates the
// puller) and the admin add/update RPCs (which refuse a secret that resolves to
// nothing before writing it to the runefile).
//
// Order mirrors the historical precedence: dockerconfigjson, then token, then
// basic username/password, then explicit ECR keys.
func InferAuthFields(data map[string]string) (map[string]any, bool) {
	auth := map[string]any{}
	switch {
	case data[".dockerconfigjson"] != "":
		auth["type"] = "dockerconfigjson"
		auth["dockerconfigjson"] = data[".dockerconfigjson"]
	case data["token"] != "":
		auth["type"] = "token"
		auth["token"] = data["token"]
	case data["tok"] != "":
		auth["type"] = "token"
		auth["tok"] = data["tok"]
	case hasBasic(data, "username", "password"):
		auth["type"] = "basic"
		auth["username"] = data["username"]
		auth["password"] = data["password"]
	case hasBasic(data, "user", "pass"):
		auth["type"] = "basic"
		auth["user"] = data["user"]
		auth["pass"] = data["pass"]
	case data["awsAccessKeyId"] != "":
		auth["type"] = "ecr"
		auth["awsAccessKeyId"] = data["awsAccessKeyId"]
		if v, ok := data["awsSecretAccessKey"]; ok {
			auth["awsSecretAccessKey"] = v
		}
		if v, ok := data["awsSessionToken"]; ok {
			auth["awsSessionToken"] = v
		}
	default:
		return nil, false
	}
	return auth, true
}

func hasBasic(data map[string]string, userKey, passKey string) bool {
	_, hasUser := data[userKey]
	_, hasPass := data[passKey]
	return hasUser && hasPass
}
