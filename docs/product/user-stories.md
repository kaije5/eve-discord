# User stories

Authoritative source for MVP user stories.

- As a player, I install the app on my own Discord account so I can use its commands anywhere without owning a server.
- As a player, I run `/eve-login` and approve access in EVE SSO so the app knows which character is mine.
- As a player, I run `/eve-test-notification` and confirm consent so I know private messages reach me before I rely on them.
- As a player, I set an alert for an item when its sell price goes above or below a number, so I hear about a good moment to sell or buy.
- As a player, I set an alert when an item's price moves a given percent away from its recent average, so I notice unusual prices without knowing the exact number.
- As a player, I choose whether an alert watches the whole region, only NPC stations, or one location, and I see which one it used in every message.
- As a player, I search for items by name while typing, so I do not need item IDs.
- As a player, I list, pause, resume and delete my alerts, and see the latest price, freshness and whether each alert is armed.
- As a player, I get one message when a condition becomes true, not a message at every check, and a new one only after it clears and returns.
- As a player who blocked the bot or removed the app, I see on `/eve-profile` that delivery stopped and how to resume it.
- As a player, I run `/eve-logout` to disconnect my character and keep my alerts unless I delete them.
- As a player, I run `/eve-delete-account` to remove everything the companion stores about me.
- As the operator, I see health, logs and metrics, back up the database safely, and rebuild Redis state from SQLite.
