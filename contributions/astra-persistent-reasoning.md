Astra persistent reasoning and model administration

Contributor fork: tbeaudouin/GoAster
Branch: goaster-customization
Feature revision: 0845a5aa5ba9f2c425b396e5fb1a40bfd9a1681a
Implementation: internal/chat/persistent_reasoning.go
Setup and behavior: docs/persistent-reasoning.md
Skill: contributed-skills/model-administration/

Select /m astra-pr to use Astra persistent reasoning within an interactive Telegram turn. It uses stored OpenAI Responses and is billed through the OpenAI API separately from any subscription. It is not a background task and does not apply to scheduled turns.

The owner/operator skill configures named presets without changing existing chat selections, tests the exact preset after approval, and restores the previous configuration if verification fails.
