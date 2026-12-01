package config

import "fmt"

func normalizeTelegram(c *Config, dir string) error {
	var err error
	if c.Telegram.TokenPath != "" {
		if c.Telegram.TokenEnv != "" {
			return fmt.Errorf("telegram.token_env and telegram.token_path are mutually exclusive")
		}
		c.Telegram.TokenPath, err = absolute(c.Telegram.TokenPath, dir)
		if err != nil {
			return err
		}
	} else if c.Telegram.TokenEnv == "" {
		c.Telegram.TokenEnv = "TELEGRAM_BOT_TOKEN"
	}
	// Deprecated allowlists migrate automatically: positive approved_user_ids
	// (plus orphan positive approved_chat_ids) become allowed_users, and
	// negative approved_chat_ids become allowed_groups. Mixing old and new
	// keys is rejected so the operator resolves the conflict explicitly.
	// Group-only members gain private access via this migration; trim
	// allowed_users afterwards if that is undesired.
	hasLegacy := len(c.Telegram.ApprovedUsers) > 0 || len(c.Telegram.ApprovedChats) > 0
	hasNew := len(c.Telegram.AllowedUsers) > 0 || len(c.Telegram.AllowedGroups) > 0
	if hasLegacy && hasNew {
		return fmt.Errorf("telegram.approved_user_ids/approved_chat_ids were replaced by telegram.allowed_users and telegram.allowed_groups; remove the old keys")
	}
	if hasLegacy {
		seen := map[int64]bool{}
		for _, id := range c.Telegram.ApprovedUsers {
			if id <= 0 {
				continue
			}
			if !seen[id] {
				seen[id] = true
				c.Telegram.AllowedUsers = append(c.Telegram.AllowedUsers, id)
			}
		}
		for _, id := range c.Telegram.ApprovedChats {
			if id > 0 {
				if !seen[id] {
					seen[id] = true
					c.Telegram.AllowedUsers = append(c.Telegram.AllowedUsers, id)
				}
			} else if id < 0 {
				c.Telegram.AllowedGroups = append(c.Telegram.AllowedGroups, id)
			}
		}
		c.Telegram.ApprovedUsers = nil
		c.Telegram.ApprovedChats = nil
	}
	for _, id := range c.Telegram.AllowedUsers {
		if id <= 0 {
			return fmt.Errorf("telegram.allowed_users must contain positive IDs")
		}
	}
	for _, id := range c.Telegram.AllowedGroups {
		if id >= 0 {
			return fmt.Errorf("telegram.allowed_groups must contain negative IDs")
		}
	}
	for _, admin := range c.Telegram.AdminUsers {
		approved := false
		for _, user := range c.Telegram.AllowedUsers {
			approved = approved || admin == user
		}
		if admin <= 0 || !approved {
			return fmt.Errorf("telegram.admin_user_ids must contain positive IDs from allowed_users")
		}
	}
	return nil
}
