"""Generates the two development realms (afya-realm.json, platform-realm.json).

Everything here is a throwaway development value: the passwords, client secrets and the
one-time-password secret are published in this repository on purpose, so the local stack works
without setup. Nothing in production uses them. Run `python gen_realms.py` after editing.
"""
import json

OTP_SECRET = "afya-dev-only-totp-secret"  # raw secret; the authenticator's base32 is its UTF-8 bytes

def flow(alias):
    # Password at level 1, a one-time password at level 2, and level 2 asked for on every sign-in
    # (loa-max-age 0), so a token from this realm always carries a second factor.
    return {
        "authenticationFlows": [
            {"alias": alias, "providerId": "basic-flow", "topLevel": True, "builtIn": False, "authenticationExecutions": [
                {"authenticator": "auth-cookie", "requirement": "ALTERNATIVE", "priority": 10, "userSetupAllowed": False, "autheticatorFlow": False},
                {"flowAlias": alias + " forms", "requirement": "ALTERNATIVE", "priority": 20, "userSetupAllowed": False, "autheticatorFlow": True},
            ]},
            {"alias": alias + " forms", "providerId": "basic-flow", "topLevel": False, "builtIn": False, "authenticationExecutions": [
                {"flowAlias": alias + " level 1", "requirement": "CONDITIONAL", "priority": 10, "userSetupAllowed": False, "autheticatorFlow": True},
                {"flowAlias": alias + " level 2", "requirement": "CONDITIONAL", "priority": 20, "userSetupAllowed": False, "autheticatorFlow": True},
            ]},
            {"alias": alias + " level 1", "providerId": "basic-flow", "topLevel": False, "builtIn": False, "authenticationExecutions": [
                {"authenticator": "conditional-level-of-authentication", "authenticatorConfig": alias + " loa 1", "requirement": "REQUIRED", "priority": 10, "userSetupAllowed": False, "autheticatorFlow": False},
                {"authenticator": "auth-username-password-form", "requirement": "REQUIRED", "priority": 20, "userSetupAllowed": False, "autheticatorFlow": False},
            ]},
            {"alias": alias + " level 2", "providerId": "basic-flow", "topLevel": False, "builtIn": False, "authenticationExecutions": [
                {"authenticator": "conditional-level-of-authentication", "authenticatorConfig": alias + " loa 2", "requirement": "REQUIRED", "priority": 10, "userSetupAllowed": False, "autheticatorFlow": False},
                {"authenticator": "auth-otp-form", "requirement": "REQUIRED", "priority": 20, "userSetupAllowed": False, "autheticatorFlow": False},
            ]},
        ],
        "authenticatorConfig": [
            {"alias": alias + " loa 1", "config": {"loa-condition-level": "1", "loa-max-age": "36000"}},
            {"alias": alias + " loa 2", "config": {"loa-condition-level": "2", "loa-max-age": "0"}},
        ],
        "browserFlow": alias,
    }

def user(name, email, display, password):
    first, _, last = display.partition(" ")
    return {
        "username": name, "email": email, "emailVerified": True, "enabled": True, "firstName": first, "lastName": last,
        "credentials": [
            {"type": "password", "value": password, "temporary": False},
            {"type": "otp", "userLabel": "dev authenticator",
             "secretData": json.dumps({"value": OTP_SECRET}),
             "credentialData": json.dumps({"subType": "totp", "digits": 6, "counter": 0, "period": 30, "algorithm": "HmacSHA1"})},
        ],
    }

def client(cid, secret, redirect, web_origin):
    return {
        "clientId": cid, "enabled": True, "protocol": "openid-connect", "publicClient": False, "secret": secret,
        "standardFlowEnabled": True, "directAccessGrantsEnabled": False, "implicitFlowEnabled": False,
        "redirectUris": [redirect], "webOrigins": [web_origin], "fullScopeAllowed": False,
        "defaultClientScopes": ["web-origins", "acr", "profile", "roles", "basic", "email"],
        "attributes": {
            "pkce.code.challenge.method": "S256",
            "default.acr.values": "2",
            "post.logout.redirect.uris": web_origin + "/*",
        },
    }

def realm(name, display, clients, users, extra=None):
    alias = name + " browser 2fa"
    r = {
        "realm": name, "displayName": display, "enabled": True, "sslRequired": "none",
        "registrationAllowed": False, "resetPasswordAllowed": False, "loginWithEmailAllowed": True,
        "attributes": {"acr.loa.map": json.dumps({"1": 1, "2": 2}), "frontendUrl": ""},
        "clients": clients, "users": users,
    }
    r.update(flow(alias))
    r.update(extra or {})
    return r

admin = {
    "clientId": "afya-admin", "enabled": True, "protocol": "openid-connect", "publicClient": False,
    "secret": "afya-admin-dev-secret", "serviceAccountsEnabled": True, "standardFlowEnabled": False,
    "directAccessGrantsEnabled": False, "fullScopeAllowed": True,
}
admin_user = {
    "username": "service-account-afya-admin", "enabled": True, "serviceAccountClientId": "afya-admin",
    "clientRoles": {"realm-management": ["manage-realm", "manage-users", "view-users", "query-users", "view-realm", "query-groups"]},
}

afya = realm("afya", "Afya Poa (development)",
    [client("afya-api", "afya-api-dev-secret", "http://localhost:8080/auth/callback", "http://localhost:3000"), admin],
    [user("dr.test", "dr.test@afyapoa.example", "Dr Test", "dev-password-1"), admin_user],
    {"organizationsEnabled": True})
platform = realm("platform", "Afya Poa platform (development)",
    [client("console", "console-dev-secret", "http://localhost:8081/auth/callback", "http://localhost:3001")],
    [user("operator.test", "operator.test@afyapoa.example", "Operator Test", "dev-password-2")])

for fname, r in (("afya-realm.json", afya), ("platform-realm.json", platform)):
    with open(fname, "w", encoding="utf-8", newline="\n") as f:
        json.dump(r, f, indent=2)
        f.write("\n")
print("written")
