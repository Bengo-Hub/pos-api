-- Cash control (C11, C13, C32): approval requests routed by the tenant's ladder, off-system receipt
-- sheets and their lines, and the request body hash that makes an Idempotency-Key replay with a
-- different body a 422.
-- Create "approval_requests" table
CREATE TABLE "approval_requests" ("id" uuid NOT NULL, "tenant_id" uuid NOT NULL, "outlet_id" uuid NULL, "device_id" character varying NULL, "action" character varying NOT NULL, "amount" double precision NOT NULL DEFAULT 0, "currency" character varying NULL, "requested_by" uuid NOT NULL, "requested_by_name" character varying NULL, "reason" text NULL, "entity_type" character varying NULL, "entity_id" character varying NULL, "context" jsonb NULL, "levels" jsonb NULL, "approvals_per_level" bigint NOT NULL DEFAULT 1, "current_level" bigint NOT NULL DEFAULT 0, "approvals" jsonb NULL, "status" character varying NOT NULL DEFAULT 'pending', "critical" boolean NOT NULL DEFAULT false, "decided_by" uuid NULL, "decline_reason" text NULL, "decided_at" timestamptz NULL, "consumed_at" timestamptz NULL, "expires_at" timestamptz NOT NULL, "created_at" timestamptz NOT NULL, "updated_at" timestamptz NOT NULL, PRIMARY KEY ("id"));
-- Create index "approvalrequest_tenant_id_status_created_at" to table: "approval_requests"
CREATE INDEX "approvalrequest_tenant_id_status_created_at" ON "approval_requests" ("tenant_id", "status", "created_at");
-- Create index "approvalrequest_tenant_id_requested_by" to table: "approval_requests"
CREATE INDEX "approvalrequest_tenant_id_requested_by" ON "approval_requests" ("tenant_id", "requested_by");
-- Create "off_system_sheets" table
CREATE TABLE "off_system_sheets" ("id" uuid NOT NULL, "tenant_id" uuid NOT NULL, "outlet_id" uuid NOT NULL, "business_date" timestamptz NOT NULL, "book_number" character varying NULL, "series_start" bigint NULL, "series_end" bigint NULL, "sheet_total" double precision NOT NULL DEFAULT 0, "bank_total" double precision NULL, "currency" character varying NULL, "status" character varying NOT NULL DEFAULT 'draft', "version" bigint NOT NULL DEFAULT 0, "photos" jsonb NULL, "note" text NULL, "reject_reason" text NULL, "created_by" uuid NOT NULL, "decided_by" uuid NULL, "decided_at" timestamptz NULL, "photos_deleted_at" timestamptz NULL, "created_at" timestamptz NOT NULL, "updated_at" timestamptz NOT NULL, PRIMARY KEY ("id"));
-- Create index "offsystemsheet_tenant_id_status_business_date" to table: "off_system_sheets"
CREATE INDEX "offsystemsheet_tenant_id_status_business_date" ON "off_system_sheets" ("tenant_id", "status", "business_date");
-- Create index "offsystemsheet_tenant_id_outlet_id_book_number" to table: "off_system_sheets"
CREATE INDEX "offsystemsheet_tenant_id_outlet_id_book_number" ON "off_system_sheets" ("tenant_id", "outlet_id", "book_number");
-- Create "off_system_sheet_lines" table
CREATE TABLE "off_system_sheet_lines" ("id" uuid NOT NULL, "tenant_id" uuid NOT NULL, "receipt_number" character varying NOT NULL, "customer_name" character varying NULL, "customer_phone" character varying NULL, "amount" double precision NOT NULL DEFAULT 0, "payment_method" character varying NULL, "payment_reference" character varying NULL, "items" jsonb NULL, "flags" jsonb NULL, "posted_order_number" character varying NULL, "posted_order_id" uuid NULL, "created_at" timestamptz NOT NULL, "updated_at" timestamptz NOT NULL, "sheet_id" uuid NOT NULL, PRIMARY KEY ("id"), CONSTRAINT "off_system_sheet_lines_off_system_sheets_lines" FOREIGN KEY ("sheet_id") REFERENCES "off_system_sheets" ("id") ON UPDATE NO ACTION ON DELETE NO ACTION);
-- Create index "offsystemsheetline_tenant_id_receipt_number" to table: "off_system_sheet_lines"
CREATE INDEX "offsystemsheetline_tenant_id_receipt_number" ON "off_system_sheet_lines" ("tenant_id", "receipt_number");
-- Create index "offsystemsheetline_sheet_id" to table: "off_system_sheet_lines"
CREATE INDEX "offsystemsheetline_sheet_id" ON "off_system_sheet_lines" ("sheet_id");
-- Modify "idempotency_keys" table
ALTER TABLE "idempotency_keys" ADD COLUMN "request_hash" character varying NOT NULL DEFAULT '';
