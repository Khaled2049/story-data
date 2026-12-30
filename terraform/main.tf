resource "google_project_service" "run" {
  service            = "run.googleapis.com"
  disable_on_destroy = false
}

resource "google_project_service" "secretmanager" {
  service            = "secretmanager.googleapis.com"
  disable_on_destroy = false
}

data "google_service_account" "runtime" {
  account_id = "novelsync-story-data-run"
  project    = var.project_id
}

# Runs migrations, and is the only identity that can read the owner URL.
# Pre-created; see docs/database-roles.md.
data "google_service_account" "migrate" {
  account_id = "novelsync-story-data-migrate"
  project    = var.project_id
}

# Schema owner (neondb_owner). Read only by the migrate job.
data "google_secret_manager_secret" "database_url" {
  secret_id = "story-data-neon-database-url"
  project   = var.project_id
}

resource "google_secret_manager_secret_iam_member" "database_url" {
  secret_id = data.google_secret_manager_secret.database_url.secret_id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${data.google_service_account.migrate.email}"
}

resource "google_secret_manager_secret_iam_member" "database_url_app" {
  secret_id = google_secret_manager_secret.database_url_app.secret_id
  role      = "roles/secretmanager.secretAccessor"
  member    = "serviceAccount:${data.google_service_account.runtime.email}"
}

# /v1/admin/* verifies tokens with the revocation check, which looks the user up
# in Firebase Auth; without this every admin request fails with 401.
resource "google_project_iam_member" "runtime_firebase_auth_viewer" {
  project = var.project_id
  role    = "roles/firebaseauth.viewer"
  member  = "serviceAccount:${data.google_service_account.runtime.email}"
}

resource "google_cloud_run_v2_service" "api" {
  name     = "novelsync-story-data"
  location = var.region
  ingress  = "INGRESS_TRAFFIC_ALL"

  template {
    service_account = data.google_service_account.runtime.email

    # An instance has 10 database connections and 512 MiB. The default of 80
    # requests at once would queue most of them and hold their responses in
    # memory together. The server gives up on a request after 30 seconds.
    max_instance_request_concurrency = 20
    timeout                          = "60s"

    scaling {
      min_instance_count = 0
      max_instance_count = 5
    }

    containers {
      image = var.image

      ports { container_port = 8080 }
      resources { limits = { cpu = "1", memory = "512Mi" } }

      env {
        name  = "AUTH_MODE"
        value = "production"
      }
      env {
        name  = "FIREBASE_PROJECT_ID"
        value = var.firebase_project_id
      }
      env {
        name  = "CORS_ORIGINS"
        value = join(",", var.cors_origins)
      }
      env {
        name = "DATABASE_URL"
        value_source {
          secret_key_ref {
            secret  = google_secret_manager_secret.database_url_app.secret_id
            version = "latest"
          }
        }
      }
      # This role cannot run DDL; the migrate job ran first. Startup only
      # checks the schema is current.
      env {
        name  = "MIGRATE_ON_START"
        value = "false"
      }
      # A backend asserting X-User-ID must present a Google ID token from one
      # of these accounts, for one of these audiences. No shared secret.
      env {
        name  = "SERVICE_ACCOUNTS"
        value = join(",", var.service_accounts)
      }
      env {
        name  = "SERVICE_AUDIENCES"
        value = join(",", var.service_audiences)
      }
    }
  }

  depends_on = [
    google_project_service.run,
    google_secret_manager_secret_iam_member.database_url_app,
    google_secret_manager_secret_version.login["api"],
    postgresql_grant_role.login["api"],
  ]
}

resource "google_cloud_run_v2_service_iam_member" "public" {
  name     = google_cloud_run_v2_service.api.name
  location = var.region
  role     = "roles/run.invoker"
  member   = "allUsers"
}

# Full recommendation-signal derivation. This is a job rather than part of the
# API process because it scans the social and reading-progress tables end to
# end. The recommendations stack owns the workflow that invokes it after the
# catalog ingest and before the aggregate refresh.
resource "google_cloud_run_v2_job" "sync_recs" {
  name     = "novelsync-story-data-sync-recs"
  location = var.region

  template {
    task_count  = 1
    parallelism = 1

    template {
      service_account = data.google_service_account.runtime.email
      max_retries     = 1
      timeout         = "600s"

      containers {
        image = var.image
        args  = ["sync-recs"]

        resources {
          limits = {
            cpu    = "1"
            memory = "512Mi"
          }
        }

        env {
          name = "DATABASE_URL"
          value_source {
            secret_key_ref {
              secret  = google_secret_manager_secret.database_url_app.secret_id
              version = "latest"
            }
          }
        }
      }
    }
  }

  depends_on = [
    google_project_service.run,
    google_secret_manager_secret_iam_member.database_url_app,
    google_secret_manager_secret_version.login["api"],
    postgresql_grant_role.login["api"],
  ]
}

# Applies migrations as the schema owner, then exits. The deploy workflow
# updates and runs it before the API revision, which cannot run DDL.
resource "google_cloud_run_v2_job" "migrate" {
  name     = "novelsync-story-data-migrate"
  location = var.region

  template {
    task_count  = 1
    parallelism = 1

    template {
      service_account = data.google_service_account.migrate.email
      max_retries     = 0
      timeout         = "600s"

      containers {
        image = var.image
        args  = ["migrate"]

        resources {
          limits = {
            cpu    = "1"
            memory = "512Mi"
          }
        }

        env {
          name = "DATABASE_URL"
          value_source {
            secret_key_ref {
              secret  = data.google_secret_manager_secret.database_url.secret_id
              version = "latest"
            }
          }
        }
      }
    }
  }

  depends_on = [
    google_project_service.run,
    google_secret_manager_secret_iam_member.database_url,
  ]
}

output "service_url" { value = google_cloud_run_v2_service.api.uri }

output "migrate_job_name" {
  value = google_cloud_run_v2_job.migrate.name
}

output "sync_recs_job_name" {
  value = google_cloud_run_v2_job.sync_recs.name
}
