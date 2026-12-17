redis.call("DEL", KEYS[1])
redis.call("PUBLISH", KEYS[2], "reset:*")
