# Privacy policy: Solar Planner for iPhone

Last updated: 27 December 2026

The Solar Planner iPhone app shows and controls a Solar Planner server that you
run yourself, or that someone you know runs for you.

## What the developer collects

Nothing. The app has no account, no analytics, no advertising and no tracking,
and it does not send data to the developer.

## What the app stores

The servers you add (name, address and any HTTP headers you enter, such as an
access token) are stored in the app's preferences on your iPhone. They may be
part of your device backups. Remove a server under **Sites** to delete it, or
delete the app to delete everything.

## What the app sends, and where

The app talks only to the servers you add. It reads energy, price and car data
from them and sends the actions you choose, such as starting a charge. If you
enter an `http://` address, that traffic is not encrypted; use `https://` or a
VPN outside your own network.

The demo site runs entirely on your iPhone.

## AI chat

The AI chat is available only when the person running the server has turned it
on and added a key for an AI provider: Anthropic (Claude) or DeepSeek, or a
compatible service at an address they set. When you
send a message, the app sends the conversation to your server. The server
passes it to that provider together with the current charge plan and recent
savings figures, so the AI can answer. The provider handles that data under its
own terms and privacy policy. If you don't use the chat, the app sends no chat
messages. Don't write personal information in the chat.

In the demo site, chat answers are made on your iPhone and nothing is sent.

## The server

The server keeps its own records and may contact other services, such as price
and solar forecast providers, depending on how it is set up. The person running
it is responsible for that data and can delete it.

## Apple

Apple may share crash and usage information with the developer if you have
allowed that in your iPhone's settings. See Apple's privacy policy.

## Questions

Open an issue at <https://github.com/segadora/solar-planner/issues>. Issues are
public, so leave out personal information.
