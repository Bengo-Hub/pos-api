-- Repair jobs link their customer to the MarketFlow CRM contact (data ownership, 8 December 2026);
-- the phone and name stay as the intake snapshot.
-- Modify "repair_jobs" table
ALTER TABLE "repair_jobs" ADD COLUMN "crm_contact_id" uuid NULL;
-- Create index "repairjob_crm_contact_id" to table: "repair_jobs"
CREATE INDEX "repairjob_crm_contact_id" ON "repair_jobs" ("crm_contact_id");
