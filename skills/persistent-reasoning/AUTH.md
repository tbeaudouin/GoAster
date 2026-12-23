# Authentication

Use the paired Telegram conversation. The runtime checks for OPENAI_API_KEY in protected settings without returning its value. Never read or request the key in chat. If it is missing, direct the owner to private /env using the goaster-env skill. No change to chat login mode is needed.
