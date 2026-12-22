import json, sys, urllib.request as u
B = sys.argv[1] if len(sys.argv) > 1 else "http://127.0.0.1:8083"
r = u.Request(B + "/api/login", data=json.dumps({"username": "admin", "password": "qwe123qwe"}).encode(),
              headers={"Content-Type": "application/json"})
obj = json.loads(u.urlopen(r).read())
print("envelope:", list(obj))
print("result:", list(obj["result"]))
print("token payload:", json.loads(__import__("base64").urlsafe_b64decode(obj["result"]["token"].split(".")[1] + "==")))
