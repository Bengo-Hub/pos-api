package yearrecap

import "github.com/Bengo-Hub/httpware/recap"

// Wording of pos-api's own card keys. Shared keys (revenue, orders, top_items, best_day and the
// rest) are worded in httpware/recap so every service says them alike.
func init() {
	recap.RegisterCopy("points_issued",
		recap.Copy{Title: "Loyalty points", Caption: "Your customers earned {display} loyalty points."},
		recap.Copy{Title: "Pointi za uaminifu", Caption: "Wateja wako walipata pointi {display} za uaminifu."})
	recap.RegisterCopy("top_staff",
		recap.Copy{Title: "Top of the team", Caption: "{label} served the most this year: {display}."},
		recap.Copy{Title: "Bora wa timu", Caption: "{label} alihudumia zaidi mwaka huu: {display}."})
	recap.RegisterCopy("outlets_active",
		recap.Copy{Title: "Outlets", Caption: "{display} outlets made sales this year."},
		recap.Copy{Title: "Matawi", Caption: "Matawi {display} yaliuza mwaka huu."})
}
