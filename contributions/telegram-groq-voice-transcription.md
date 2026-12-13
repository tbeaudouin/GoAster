Telegram voice and audio transcription with Groq

Contributor fork: tbeaudouin/GoAster
Branch: goaster-customization
Revision: d634fd0460dc11ceaed5c979e86eabc253411973
Implementation: internal/telegram/voice.go and internal/telegram/adapter.go
Tests: internal/telegram/voice_test.go and internal/telegram/voice_group_order_test.go

Transcribes Telegram voice notes and audio files using Groq’s whisper-large-v3-turbo model, displays the transcript in the conversation, and sends it to the agent as text. Configure GROQ_API_KEY through GoAster’s protected environment flow. Audio is limited to 20 MiB and 10 minutes and is sent to Groq for transcription. Send audio without a caption or other media.
