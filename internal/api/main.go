package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go/service/ec2"
	"github.com/aws/aws-sdk-go/service/secretsmanager"
	"github.com/aws/aws-sdk-go/service/sns"
	"github.com/aws/aws-sdk-go/service/sqs"
	"github.com/gorilla/handlers"
	"github.com/gorilla/mux"
	"github.com/olahol/melody"
	"github.com/pixlise/core/v5/api/config"
	"github.com/pixlise/core/v5/api/dataimport"
	"github.com/pixlise/core/v5/api/dbCollections"
	"github.com/pixlise/core/v5/api/endpoints"
	queryparams "github.com/pixlise/core/v5/api/endpoints/query-params"
	"github.com/pixlise/core/v5/api/filepaths"
	"github.com/pixlise/core/v5/api/job"
	jobmanager "github.com/pixlise/core/v5/api/job/manager"
	"github.com/pixlise/core/v5/api/memoisation"
	"github.com/pixlise/core/v5/api/notificationSender"
	"github.com/pixlise/core/v5/api/permission"
	apiRouter "github.com/pixlise/core/v5/api/router"
	"github.com/pixlise/core/v5/api/services"
	"github.com/pixlise/core/v5/api/ws"
	"github.com/pixlise/core/v5/api/ws/wsHelpers"
	"github.com/pixlise/core/v5/core/awsutil"
	"github.com/pixlise/core/v5/core/fileaccess"
	"github.com/pixlise/core/v5/core/idgen"
	"github.com/pixlise/core/v5/core/jwtparser"
	"github.com/pixlise/core/v5/core/logger"
	"github.com/pixlise/core/v5/core/mongoDBConnection"
	"github.com/pixlise/core/v5/core/multipartupload"
	"github.com/pixlise/core/v5/core/scan"
	"github.com/pixlise/core/v5/core/singleinstance"
	"github.com/pixlise/core/v5/core/timestamper"
	"github.com/pixlise/core/v5/core/utils"
	protos "github.com/pixlise/core/v5/generated-protos"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

func main() {
	// This was added for a profiler to be able to connect, otherwise uses no reasources really
	go func() {
		http.ListenAndServe(":1234", nil)
	}()
	// This is for prometheus
	go func() {
		http.Handle("/metrics", promhttp.Handler())
		http.ListenAndServe(":2112", nil)
	}()

	// Deprecated now: rand.Seed(time.Now().UnixNano())

	// Invent an instance ID if we don't already have one set (eg the instance id of the EC2 we're running on!)
	fmt.Printf("PIXLISE API version \"%v\" starting...\n", services.ApiVersion)
	instanceId, _, err := utils.GetInstanceId()
	if err != nil {
		fmt.Printf("Assuming not running in EC2 due to failure to retrieve EC2 instance id: %v\n", err)
	}
	fmt.Printf("InstanceId for this API run: \"%v\"\n", instanceId)

	// Turn off date+time prefixing of log msgs, we have timestamps captured in other ways
	log.SetFlags(0)

	cfg := loadConfig()

	////////////////////////////////////////////////////
	// Set up WebSocket server
	// Looks like the default config for melody is to expect a ping at least every 54seconds
	m := melody.New()

	svcs := initServices(&cfg, m, instanceId)

	// Set web socket configs
	if cfg.WSWriteWaitMs > 0 {
		m.Config.WriteWait = time.Duration(cfg.WSWriteWaitMs) * time.Millisecond
	}
	if cfg.WSPongWaitMs > 0 {
		m.Config.PongWait = time.Duration(cfg.WSPongWaitMs) * time.Millisecond
	}
	if cfg.WSPingPeriodMs > 0 {
		m.Config.PingPeriod = time.Duration(cfg.WSPingPeriodMs) * time.Millisecond
	}
	if cfg.WSMaxMessageSize > 0 {
		m.Config.MaxMessageSize = int64(cfg.WSMaxMessageSize)
	}
	if cfg.WSMessageBufferSize > 0 {
		m.Config.MessageBufferSize = int(cfg.WSMessageBufferSize)
	}
	if cfg.MaxFileCacheAgeSec > 0 {
		wsHelpers.MaxFileCacheAgeSec = int64(cfg.MaxFileCacheAgeSec)
	}
	if cfg.MaxFileCacheSizeBytes > 0 {
		wsHelpers.MaxFileCacheSizeBytes = uint64(cfg.MaxFileCacheSizeBytes)
	}

	fmt.Printf("Web socket config: %+v\n", m.Config)
	ws := ws.MakeWSHandler(m, svcs)

	svcs.Notifier = notificationSender.MakeNotificationSender(instanceId, svcs.MongoDB, svcs.IDGen, svcs.TimeStamper, svcs.Log, getPIXLISELinkBase(svcs.Config.EnvironmentName), ws, m)

	// Create event handlers for websocket
	m.HandleConnect(ws.HandleConnect)
	m.HandleDisconnect(ws.HandleDisconnect)
	//m.HandleMessage(ws.HandleMessage) <-- For now we don't accept text messages in web socket, all protobuf binary!
	m.HandleMessageBinary(ws.HandleMessage)

	////////////////////////////////////////////////////
	// Set up HTTP server

	muxRouter := mux.NewRouter() //.StrictSlash(true)
	// Should we use StrictSlash??

	router := apiRouter.NewAPIRouter(svcs, muxRouter)

	// Root request which shows status HTML page
	router.AddPublicHandler("/", "GET", endpoints.RootRequest)

	// User requesting version as protobuf
	router.AddPublicHandler("/version-binary", "GET", endpoints.GetVersionProtobuf)
	// User requesting version as JSON
	router.AddPublicHandler("/version-json", "GET", endpoints.GetVersionJSON)

	// User requesting public reviewer login credentials to bypass auth
	router.AddPublicHandler("/magiclink", "POST", endpoints.PostMagicLinkLoginInfo)

	// Requesting images
	router.AddCacheControlledStreamHandler(
		apiRouter.MakeEndpointPath("/images/"+apiRouter.UrlStreamDownloadIndicator, queryparams.ScanIdentifier, queryparams.FileNameIdentifier),
		apiRouter.MakeMethodPermission("GET", permission.PermPublic),
		endpoints.GetImage,
	)

	// Generic large file uploading - once a file is uploaded it's cached for a while, in the mean time
	// clients must trigger the appropriate import using the file name for it to be imported. Otherwise
	// the file times out and gets garbage collected. Supports uploading in chunks and resuming.
	// NOTE: This works across instances! Saves to S3 as it goes
	router.AddGenericHandler("/file", apiRouter.MakeMethodPermission("PUT", "EDIT_SCAN"), endpoints.PutFileData)

	router.AddGenericHandler("/scan-files", apiRouter.MakeMethodPermission("PUT", "EDIT_SCAN"), endpoints.PutScanFile)
	router.AddGenericHandler(
		apiRouter.MakeEndpointPath("/scan-files/"+apiRouter.UrlStreamDownloadIndicator, queryparams.ScanIdentifier, endpoints.ScanFileIdentifier),
		apiRouter.MakeMethodPermission("GET", permission.PermPublic),
		endpoints.GetScanFile,
	)

	router.AddGenericHandler("/workspace-automation-template", apiRouter.MakeMethodPermission("PUT", "PIXLISE_ADMIN"), endpoints.PutWorkspaceAutomationTemplate)
	router.AddGenericHandler(
		apiRouter.MakeEndpointPath("/workspace-automation-template/"+apiRouter.UrlStreamDownloadIndicator, endpoints.WorkspaceAutomationIdentifier),
		apiRouter.MakeMethodPermission("GET", permission.PermPublic),
		endpoints.GetWorkspaceAutomationTemplate,
	)

	router.AddGenericHandler("/memoise", apiRouter.MakeMethodPermission("GET", permission.PermPublic), endpoints.GetMemoise)
	router.AddGenericHandler("/memoise", apiRouter.MakeMethodPermission("PUT", permission.PermPublic), endpoints.PutMemoise)

	// WS initiation - token retrieval to be allowed to create socket
	router.AddGenericHandler("/ws-connect", apiRouter.MakeMethodPermission("GET", permission.PermPublic), ws.HandleBeginWSConnection)

	// Actual web socket creation, expects the HTTP upgrade header
	router.AddPublicHandler("/ws", "GET", ws.HandleSocketCreation)

	// Setup middleware
	routePermissions := router.GetPermissions()
	printRoutePermissions(routePermissions)

	jwtValidator := svcs.JWTReader.GetValidator()
	authware := endpoints.AuthMiddleWareData{
		RoutePermissionsRequired: routePermissions,
		JWTValidator:             jwtValidator,
		Logger:                   svcs.Log,
	}
	logware := endpoints.LoggerMiddleware{
		APIServices:  svcs,
		JwtValidator: jwtValidator,
	}

	promware := endpoints.PrometheusMiddleware

	router.Router.Use(authware.Middleware, logware.Middleware, promware)

	// Now also log this to the world...
	svcs.Log.Infof("API version \"%v\" started...", services.ApiVersion)

	// Start listening for job status changes for auto-import-*
	handler := autoImportHandler{
		instanceId,
		svcs,
	}

	go job.ListenForExternalTriggeredJobs(dataimport.JobIDAutoImportPrefix, handler.handleAutoImportJobStatus, svcs.MongoDB, svcs.Log)
	go memoisation.RunMemoisationGarbageCollector(uint32(cfg.MemoisationGCIntervalSec), uint32(cfg.MaxUnretrievedMemoisationAgeSec), svcs.MongoDB, svcs.TimeStamper, svcs.Log)
	go garbageCollectMultiPartUploads(600, svcs.MultiPartUpload, svcs.Log)
	go garbageCollectEC2(3600, svcs.JobManager, svcs.Log)

	log.Fatal(
		http.ListenAndServe(":8080",
			handlers.CORS(
				handlers.AllowedHeaders([]string{"X-Requested-With", "Content-Type", "Authorization"}),
				handlers.AllowedMethods([]string{"GET", "POST", "PUT", "DELETE", "HEAD", "OPTIONS"}),
				handlers.AllowedOrigins([]string{"*"}))(router.Router)))
}

func garbageCollectMultiPartUploads(intervalSec int, mpu *multipartupload.MultiPartUploadHandler, l logger.ILogger) {
	for range time.Tick(time.Second * time.Duration(intervalSec)) {
		if err := mpu.GarbageCollect(); err != nil {
			l.Errorf("Failed to garbage collect multi-part uploads: %v", err)
		}
	}
}

func garbageCollectEC2(intervalSec int, jm services.JobManagerInterface, l logger.ILogger) {
	for range time.Tick(time.Second * time.Duration(intervalSec)) {
		if err := jm.GarbageCollect(); err != nil {
			l.Errorf("Failed to garbage collect EC2s: %v", err)
		}
	}
}

func loadConfig() config.APIConfig {
	cfg, err := config.Init()
	if err != nil {
		log.Fatalf("Something went wrong with API config. Error: %v\n", err)
	}

	// Show the config
	cfgJSON, err := json.MarshalIndent(cfg, "", utils.PrettyPrintIndentForJSON)
	if err != nil {
		log.Fatalf("Error trying to display config\n")
	}

	cfgStr := string(cfgJSON)
	log.Println("API startup configuration:")
	log.Println(cfgStr)
	return cfg
}

func makeScanFilesFS(cfg *config.APIConfig, fs fileaccess.FileAccess) fileaccess.FileAccess {
	if len(cfg.ScanFilesLocalPath) <= 0 {
		return fs
	}

	localPath, err := filepath.Abs(cfg.ScanFilesLocalPath)
	if err != nil {
		log.Fatalf("Invalid ScanFilesLocalPath: %v. Error: %v", cfg.ScanFilesLocalPath, err)
	}

	fmt.Printf("Files attached to scans will be stored locally in: %v\n", localPath)
	return fileaccess.MakeFSAccessS3Simulator(localPath)
}

func initServices(cfg *config.APIConfig, m *melody.Melody, apiInstanceId string) *services.APIServices {
	// Get a session for the bucket region
	sess, err := awsutil.GetSession()
	if err != nil {
		log.Fatalf("Failed to create AWS session. Error: %v", err)
	}

	s3svc, err := awsutil.GetS3(sess)
	if err != nil {
		log.Fatalf("Failed to create AWS S3 service. Error: %v", err)
	}

	fs := fileaccess.MakeS3Access(s3svc)

	// TODO: Remove this once we switch to new environments and have full control over our configs again
	//       This is only here so we can run easily on old environments without editing their configs!

	// If we have no job config yet, read it as a separate file
	if len(cfg.Jobs.RunnerDockerImage) <= 0 {
		fmt.Println("Reading job config from separate file...")
		err = config.ReadJobRunningConfig(cfg, fs)
		if err != nil {
			fmt.Printf("WARNING: Failed to read job config: %v\n", err)
		} else {
			cfgJSON, err := json.MarshalIndent(cfg.Jobs, "", utils.PrettyPrintIndentForJSON)
			if err != nil {
				log.Fatalf("Error trying to display config\n")
			}

			cfgStr := string(cfgJSON)
			fmt.Printf("Job config read: %v\n", cfgStr)
		}
	}

	// Init logger - this used to be local=stdout, cloud env=cloudwatch, but we now write all logs to stdout
	// NOTE 2026 Nov eve of v5 release - we've been logging to stderr for some reason, and timestamps have just
	// been added back for this to make sense out of a docker stdout log... so switch to stdout and log times now!
	iLog := logger.MakeStdOutLogger(true)
	iLog.SetLogLevel(cfg.LogLevel)

	// Connect to mongo
	mongoClient, mongoConnectInfo, err := mongoDBConnection.ConnectToMongo(sess, cfg.MongoSecret, iLog, cfg.MongoDebug)
	if err != nil {
		log.Fatal(err)
	}

	// Get handle to the DB
	dbName := mongoDBConnection.GetDatabaseName("pixlise", cfg.EnvironmentName)
	iLog.Infof("DB name: %v", dbName)

	db := mongoClient.Database(dbName)
	/*
		// If we're in the unit test environment, drop the database so we start from scratch each time
		if cfg.EnvironmentName == "unittest" {
			log.Printf("NOTE: Environment is \"%v\", so dropping database to start fresh\n", cfg.EnvironmentName)
			db.Drop(context.TODO())
		}
	*/

	// Ensure prod doesn't have restore and impersonate enabled, so we don't overwrite it via the UI
	if strings.Contains(strings.ToLower(cfg.EnvironmentName), "prodv4") {
		cfg.RestoreEnabled = false
		cfg.ImpersonateEnabled = false
	}

	dbCollections.InitCollections(db, iLog, cfg.EnvironmentName)

	// Authenticaton for endpoints
	jwtValidator, err := jwtparser.InitJWTValidator(
		cfg.Auth0Domain,
		cfg.Auth0Namespace,
		cfg.ConfigBucket,
		filepaths.GetConfigFilePath(filepaths.Auth0PemFileName),
		fs,
	)

	if err != nil {
		log.Fatalf("Failed to init JWT validator. Error: %v", err)
	}

	jwt := jwtparser.RealJWTReader{Validator: jwtValidator, Auth0Namespace: cfg.Auth0Namespace}

	snsSvc := sns.New(sess)
	sqsSvc := sqs.New(sess)
	ec2Svc := ec2.New(sess)
	smSvc := secretsmanager.New(sess)

	ts := &timestamper.UnixTimeNowStamper{}

	// Make a multi-part upload handler allowing clients to upload large files
	mpu := multipartupload.MakeMultiPartUploadHandler(
		cfg.ManualUploadBucket,
		"MultiPartUploads",
		uint64(cfg.CompletedFileGCTimeoutSec),  // If an upload completes, we can delete it quick as it's probably been processed already
		uint64(cfg.IncompleteFileGCTimeoutSec), // If an upload is incomplete, delete it later, leaving time for resuming
		fs,
		ts,
		iLog)

	// Set up services
	svcs := &services.APIServices{
		Config:           *cfg,
		Log:              iLog,
		S3:               s3svc,
		SNS:              awsutil.RealSNS{SNS: snsSvc},
		SQS:              awsutil.RealSQS{SQS: sqsSvc},
		EC2:              ec2Svc,
		SecretsManager:   smSvc,
		FS:               fs,
		ScanFilesFS:      makeScanFilesFS(cfg, fs),
		JWTReader:        jwt,
		IDGen:            &idgen.IDGen{},
		TimeStamper:      ts,
		MongoDB:          db,
		MongoConnectInfo: mongoConnectInfo,
		// Notifier is configured after ws is created
		InstanceId:      apiInstanceId,
		MultiPartUpload: mpu,
	}

	// Create job manager and point it back here
	svcs.JobManager, err = jobmanager.CreateJobManager(svcs, m, 10, true, true)
	if err != nil {
		log.Fatalf("Failed to init job manager. Error: %v", err)
	}

	return svcs
}

func getPIXLISELinkBase(env string) string {
	prefix := env
	if strings.Contains(env, "prod") {
		prefix = "www"
	}

	return fmt.Sprintf("https://%v.pixlise.org/", prefix)
}

type autoImportHandler struct {
	instanceId string
	svcs       *services.APIServices
}

func (h autoImportHandler) handleAutoImportJobStatus(status *protos.JobStatus) {
	// If we find a job has completed, check that it's an auto-triggered job, and if so, we can notify out to all our connected
	// clients about this jobs creation. We will also want to email all PIXLISE users interested in this, but for that we have
	// to resolve which of our multiple API instances will do that!

	if !strings.HasPrefix(status.JobId, dataimport.JobIDAutoImportPrefix) {
		h.svcs.Log.Errorf("handleAutoImportJobStatus got unexpected non-external id: %v", status.JobId)
		return // Just in case...
	}

	// Make sure it's a scan!
	if status.JobType != protos.JobType_JT_IMPORT_SCAN && status.JobType != protos.JobType_JT_REIMPORT_SCAN {
		h.svcs.Log.Errorf("handleAutoImportJobStatus got unexpected job type: %+v", status)
		return
	}

	if status.Status == protos.JobStatus_COMPLETE {
		h.svcs.Notifier.SysNotifyScanChanged(status.JobItemId)

		// Read the scan...
		scan, err := scan.ReadScanItem(status.JobItemId, h.svcs.MongoDB)
		if err != nil {
			h.svcs.Log.Errorf("handleAutoImportJobStatus failed to read scan for id: %v, job id: %v", status.JobItemId, status.JobId)
			return
		}

		// If the scan is not yet "complete", don't notify. For example, if we got a downlink without all spectra delivered (partial downlinks)
		if normalSpectraCount, ok := scan.ContentCounts["NormalSpectra"]; !ok {
			h.svcs.Log.Errorf("handleAutoImportJobStatus failed to get NormalSpectra count for scan: %v, job id: %v", status.JobItemId, status.JobId)
			return
		} else {
			if pseudoCount, ok2 := scan.ContentCounts["PseudoIntensities"]; !ok2 {
				h.svcs.Log.Errorf("handleAutoImportJobStatus failed to get PseudoIntensities count for scan: %v, job id: %v", status.JobItemId, status.JobId)
			} else {
				// Only FM and EM datasets will have pseudo intensities, if it's one of those, we check that we have all normal spectra downloaded
				// NOTE: we're expecting normal spectra to be twice that of psuedo-intensities, because we have A and B detectors!
				if (scan.Instrument == protos.ScanInstrument_PIXL_FM || scan.Instrument == protos.ScanInstrument_PIXL_EM) && normalSpectraCount/2 != pseudoCount {
					h.svcs.Log.Errorf("handleAutoImportJobStatus scan %v not complete, pseudo intensity count: %v, normal spectra count: %v, job id: %v. New scan notification not sent", status.JobItemId, pseudoCount, normalSpectraCount, status.JobId)
					return
				}
			}
		}

		// Determine if it's a new scan or an update
		if status.JobType == protos.JobType_JT_IMPORT_SCAN {
			// Is this an updated scan?
			if len(scan.PreviousImportTimesUnixSec) == 0 {
				// No previous times, must be new
				h.svcs.Notifier.NotifyNewScan(scan.Title, scan.Id)
			} else {
				// There are previous times, must be an update
				h.svcs.Notifier.NotifyUpdatedScan(scan.Title, scan.Id)
			}

			// If this is the first time the scan was found to be complete (we have all spectra), run auto quants
			// NOTE: We have to ensure this is only done by 1 active API instance, so we don't end up running the quant on each instance!
			h.svcs.Log.Infof("Scan complete detected, checking if auto-quantification needed...")
			sourceId := scan.Id + "-quant"
			err = singleinstance.HandleOnce(sourceId, h.instanceId, func(sourceId string) {
				runPostImportJobs(scan, h.svcs)
			}, h.svcs.MongoDB, h.svcs.TimeStamper, h.svcs.Log)

			if err != nil {
				h.svcs.Log.Errorf("Failed to HandleOnce scan import, id %v, instance %v. Error: %v", sourceId, h.instanceId, err)
			}
		} else if status.JobType == protos.JobType_JT_REIMPORT_SCAN {
			h.svcs.Notifier.NotifyUpdatedScan(scan.Title, scan.Id)
		}

		// Make sure we're not caching up older versions of the bin file locally
		wsHelpers.ClearCacheForScanId(scan.Id, h.svcs.TimeStamper, h.svcs.Log)
	}
}

func runPostImportJobs(scan *protos.ScanItem, svcs *services.APIServices) {
	// Legacy: This is how we used to run auto-quants, hard coded into the
	// quantification namespace
	// We ask it to only run if it hasn't got auto-quants already
	//quantification.RunAutoQuantifications(scan.Id, svcs, true)

	// Now we have a job manager! Tell it to run jobs
	svcs.JobManager.RunScheduledPostImportJobs(scan)
}
