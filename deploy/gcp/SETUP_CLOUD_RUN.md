# Deploying ShelfBox Serverless on Google Cloud Run + Firestore + GCS

ShelfBox supports a fully serverless, scale-to-zero GCP deployment backed by **Cloud Run (Gen2)**, **Cloud Firestore (Standard edition)**, **Cloud Storage (GCS)**, and **Firebase Authentication (Google Sign-In)** with per-user tenant isolation (`users/{uid}/...`).

## 1. Provision Firestore & Media Bucket

```bash
export PROJECT_ID=YOUR_GCP_PROJECT_ID
export REGION=europe-west1

# 1. Enable required APIs
gcloud services enable \
  run.googleapis.com \
  firestore.googleapis.com \
  storage.googleapis.com \
  secretmanager.googleapis.com \
  firebase.googleapis.com \
  identitytoolkit.googleapis.com \
  --project="${PROJECT_ID}"

# 2. Create Firestore Standard (free-tier eligible) database
gcloud firestore databases create \
  --project="${PROJECT_ID}" \
  --database="(default)" \
  --location="${REGION}" \
  --type=firestore-native \
  --edition=standard

# 3. Deploy zero-trust Firestore Security Rules (denies direct client SDK access)
npx -y firebase-tools@latest deploy --only firestore --project="${PROJECT_ID}"

# 4. Create regional GCS bucket for cover cache & scan photos (+ 30d scan cleanup lifecycle)
gcloud storage buckets create "gs://${PROJECT_ID}-shelfbox-media" \
  --project="${PROJECT_ID}" \
  --location="${REGION}" \
  --uniform-bucket-level-access \
  --public-access-prevention

gcloud storage buckets update "gs://${PROJECT_ID}-shelfbox-media" \
  --project="${PROJECT_ID}" \
  --lifecycle-file=deploy/gcp/gcs-lifecycle.json
```

## 2. Configure Firebase Authentication (Google Sign-In)

1. Attach Firebase to your GCP project (`firebase projects:addfirebase "${PROJECT_ID}"`) and register a Web App (`firebase apps:create WEB "ShelfBox Web" --project="${PROJECT_ID}"`) to obtain `FIREBASE_API_KEY` and `FIREBASE_APP_ID`.
2. Deploy the Google Sign-In configuration (`firebase deploy --only auth --project="${PROJECT_ID}"`) or enable **Google** in Firebase Console → Authentication → Sign-in method.
3. Add your custom domain (e.g. `books.example.com`) and `localhost` under **Authentication → Settings → Authorized domains**.

> [!IMPORTANT]
> **OAuth Client Isolation & API Key Referrer Rules**
> - **Keep the Firebase-managed Web OAuth 2.0 client dedicated to Firebase Auth.** Never repurpose that auto-created client for another application or remove `https://<FIREBASE_PROJECT_ID>.firebaseapp.com/__/auth/handler` from its authorized redirect URIs — doing so causes `Error 400: redirect_uri_mismatch` for all users at sign-in. If it was modified or its secret rotated, delete the stale Identity Platform `google.com` IdP config (`DELETE .../defaultSupportedIdpConfigs/google.com`) and re-provision Google Sign-In (`firebase deploy --only auth --project="${PROJECT_ID}"` or `firebase:provisionFirebaseApp`) to mint a fresh dedicated Web OAuth client.
> - **When applying HTTP referrer restrictions (`browserKeyRestrictions`) to the Firebase Web API key**, include `https://<your-domain>/*`, `https://<FIREBASE_PROJECT_ID>.firebaseapp.com/*`, and `https://<FIREBASE_PROJECT_ID>.web.app/*`, and ensure `Referrer-Policy: strict-origin-when-cross-origin` is served alongside Firebase JS SDK `>= 13.5.1` so `identitytoolkit.googleapis.com` and `securetoken.googleapis.com` receive the origin `Referer` header.

## 3. Runtime Service Account & Secrets

```bash
# Runtime service account with least-privilege Firestore + GCS access
gcloud iam service-accounts create shelfbox-run \
  --project="${PROJECT_ID}" \
  --display-name="ShelfBox Cloud Run Runtime"

gcloud projects add-iam-policy-binding "${PROJECT_ID}" \
  --member="serviceAccount:shelfbox-run@${PROJECT_ID}.iam.gserviceaccount.com" \
  --role="roles/datastore.user"

gcloud storage buckets add-iam-policy-binding "gs://${PROJECT_ID}-shelfbox-media" \
  --member="serviceAccount:shelfbox-run@${PROJECT_ID}.iam.gserviceaccount.com" \
  --role="roles/storage.objectUser"

# Required when using Vertex AI ADC (GEMINI_SERVER_BACKEND=vertex)
gcloud projects add-iam-policy-binding "${PROJECT_ID}" \
  --member="serviceAccount:shelfbox-run@${PROJECT_ID}.iam.gserviceaccount.com" \
  --role="roles/aiplatform.user"

# Cookie signing secret
openssl rand -hex 32 | tr -d '\n' | gcloud secrets create shelfbox-session-secret \
  --project="${PROJECT_ID}" --replication-policy=automatic --data-file=-

# AES-256-GCM encryption secret for BYOK Gemini API keys stored in Firestore
openssl rand -hex 32 | tr -d '\n' | gcloud secrets create shelfbox-key-encryption-secret \
  --project="${PROJECT_ID}" --replication-policy=automatic --data-file=-

# Gemini API key (used for starter-pack Shelf Vision, Summaries, and Gemini Live 1 Voice)
printf '%s' 'YOUR_GEMINI_API_KEY' | gcloud secrets create shelfbox-gemini-api-key \
  --project="${PROJECT_ID}" --replication-policy=automatic --data-file=-
```

## 4. Build & Deploy

```bash
chmod +x deploy/gcp/deploy-cloudrun.sh

# Preview safely
RUN_PROJECT="${PROJECT_ID}" \
SERVICE_ACCOUNT="shelfbox-run@${PROJECT_ID}.iam.gserviceaccount.com" \
FIREBASE_API_KEY="YOUR_WEB_API_KEY" \
FIREBASE_APP_ID="YOUR_FIREBASE_APP_ID" \
PUBLIC_BASE_URL="https://books.example.com" \
ALLOWED_ORIGINS="books.example.com" \
./deploy/gcp/deploy-cloudrun.sh --dry-run

# Deploy
RUN_PROJECT="${PROJECT_ID}" \
SERVICE_ACCOUNT="shelfbox-run@${PROJECT_ID}.iam.gserviceaccount.com" \
FIREBASE_API_KEY="YOUR_WEB_API_KEY" \
FIREBASE_APP_ID="YOUR_FIREBASE_APP_ID" \
PUBLIC_BASE_URL="https://books.example.com" \
ALLOWED_ORIGINS="books.example.com" \
./deploy/gcp/deploy-cloudrun.sh
```

## 5. Custom Domain Mapping

```bash
gcloud beta run domain-mappings create \
  --project="${PROJECT_ID}" \
  --region="${REGION}" \
  --service=shelfbox \
  --domain=books.example.com
```

Add the returned `CNAME` (`ghs.googlehosted.com.`) record to your DNS zone.
