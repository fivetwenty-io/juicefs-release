require 'erb'
require 'json'
require 'yaml'
require 'ostruct'
require 'minitest/autorun'

ROOT = File.expand_path('..', __dir__)

class RenderContext
  attr_reader :spec

  def initialize(job, properties = {}, links = {}, bootstrap = true)
    job_spec = YAML.load_file(File.join(ROOT, 'jobs', job, 'spec'))
    @properties = job_spec.fetch('properties', {}).transform_values { |value| value['default'] }.merge(properties)
    @links = links
    @spec = OpenStruct.new(id: 'local-vm', bootstrap: bootstrap)
  end

  def p(name)
    @properties.fetch(name)
  end

  def link(name)
    @links.fetch(name)
  end

  def if_link(name)
    yield @links[name] if @links.key?(name)
  end

  def render(job, template)
    ERB.new(File.read(File.join(ROOT, 'jobs', job, 'templates', template))).result(binding)
  end
end

class CloudControllerLinkTemplatesTest < Minitest::Test
  def test_registration_uses_public_api_route_and_preserves_tls_ca_json_escaping
    properties = {
      'juicefs.cf.password' => "secret\"with\nnewlines",
      'juicefs.cf.system_domain' => 'system.example.com',
      'juicefs.cf.additional_ca_certificates' => ['router-root'],
      'juicefs.acceptance.apps_domain' => 'apps.example.com'
    }
    broker = FakeLink.new({'juicefs.broker.port' => 8080, 'juicefs.broker.username' => 'broker', 'juicefs.broker.password' => 'secret'})
    links = {'juicefs_broker' => broker}

    %w[register-broker deregister-broker].each do |job|
      config = JSON.parse(RenderContext.new(job, properties, links).render(job, 'config.json.erb'))
      assert_equal 'https://api.system.example.com', config['apiURL']
      assert_equal 'router-root', config['caCert']
      assert_equal properties['juicefs.cf.password'], config['cfPassword']
    end

    links.delete('juicefs_broker')
    acceptance = JSON.parse(RenderContext.new('juicefs-acceptance-tests', properties, links).render('juicefs-acceptance-tests', 'config.json.erb'))
    assert_equal 'https://api.system.example.com', acceptance['apiURL']
    assert_equal 'router-root', acceptance['caCert']
    assert_equal properties['juicefs.acceptance.apps_domain'], acceptance['appsDomain']
  end
end

class FakeLink
  attr_reader :instances

  def initialize(properties, id = 'local-vm')
    @properties = properties
    @instances = [OpenStruct.new(id: id)]
  end

  def p(name)
    @properties.fetch(name)
  end
end

class AzureTemplatesTest < Minitest::Test
  def setup
    @metadata = {'type' => 'postgres', 'host' => 'server.postgres.database.azure.com', 'database' => 'juicefs', 'user' => 'identity', 'password' => ''}
    @storage = {'type' => 'wasb', 'bucket' => 'https://container.blob.core.windows.net', 'access_key' => 'account', 'managed_identity' => true, 'managed_identity_client_id' => 'blob-client-id'}
    @proxy = FakeLink.new({'azure_postgres_auth_proxy.port' => 15432})
    @volume = FakeLink.new({'juicefs.metadata' => @metadata, 'juicefs.storage' => @storage, 'juicefs.volume.name' => 'volume'})
  end

  def test_mounter_and_driver_use_local_proxy_and_preserve_blob_identity
    ['juicefs-volume', 'juicefs-volume-driver'].each do |job|
      props = job == 'juicefs-volume' ? {'juicefs.metadata' => @metadata, 'juicefs.storage' => @storage} : {}
      links = {'azure_postgres_proxy' => @proxy}
      links['juicefs_volume'] = @volume if job == 'juicefs-volume-driver'
      rendered = RenderContext.new(job, props, links).render(job, 'config.json.erb')
      cfg = JSON.parse(rendered)
      assert_equal '127.0.0.1', cfg['metadata']['host']
      assert_equal 15432, cfg['metadata']['port']
      assert_equal 'sslmode=disable', cfg['metadata']['options']
      assert_equal 'identity', cfg['metadata']['user']
      assert_equal true, cfg['storage']['managed_identity']
      assert_equal 'blob-client-id', cfg['storage']['managed_identity_client_id']
    end
    assert_equal 'server.postgres.database.azure.com', @metadata['host']
  end

  def test_proxy_link_requires_colocation_and_passwordless_postgres
    props = {'juicefs.metadata' => @metadata, 'juicefs.storage' => @storage}
    remote = FakeLink.new({'azure_postgres_auth_proxy.port' => 5432}, 'remote-vm')
    assert_raises(RuntimeError) { RenderContext.new('juicefs-volume', props, {'azure_postgres_proxy' => remote}).render('juicefs-volume', 'config.json.erb') }
    @metadata['password'] = 'secret'
    assert_raises(RuntimeError) { RenderContext.new('juicefs-volume', props, {'azure_postgres_proxy' => @proxy}).render('juicefs-volume', 'config.json.erb') }
    @metadata['password'] = ''
    @metadata['type'] = 'mysql'
    assert_raises(RuntimeError) { RenderContext.new('juicefs-volume', props, {'azure_postgres_proxy' => @proxy}).render('juicefs-volume', 'config.json.erb') }
  end

  def test_existing_backends_without_proxy_are_preserved
    cfg = JSON.parse(RenderContext.new('juicefs-volume-driver', {}, {'juicefs_volume' => @volume}).render('juicefs-volume-driver', 'config.json.erb'))
    assert_equal @metadata, cfg['metadata']
  end

  def test_driver_squashes_to_the_broker_directory_owner_by_default
    render = ->(props) { JSON.parse(RenderContext.new('juicefs-volume-driver', props, {'juicefs_volume' => @volume}).render('juicefs-volume-driver', 'config.json.erb'))['volume'] }
    assert_equal '2000:2000', render.call({})['allSquash']
    assert_equal '3000:3001', render.call({'juicefs.driver.all_squash' => '3000:3001'})['allSquash']
    assert_equal '', render.call({'juicefs.driver.all_squash' => ''})['allSquash']
    assert_equal '2147483647:1', render.call({'juicefs.driver.all_squash' => '2147483647:1'})['allSquash']
  end

  def test_driver_rejects_an_all_squash_account_the_metadata_engine_cannot_store
    ['2000', '2000:', ':2000', 'a:b', '-1:2000', '2000:2000:1', '4294967294:4294967294', '2147483648:2000', '2000:2147483648', '0:2000', '2000:0', 2000, true].each do |value|
      assert_raises(RuntimeError, "all_squash #{value.inspect}") do
        RenderContext.new('juicefs-volume-driver', {'juicefs.driver.all_squash' => value}, {'juicefs_volume' => @volume}).render('juicefs-volume-driver', 'config.json.erb')
      end
    end
  end

  def test_proxy_bpm_locks_listener_credentials_and_verified_tls
    props = {'azure_postgres_auth_proxy.host' => 'server.postgres.database.azure.com'}
    render = ->(extra) { YAML.safe_load(RenderContext.new('azure-postgres-auth-proxy', props.merge(extra)).render('azure-postgres-auth-proxy', 'bpm.yml.erb'))['processes'].first }
    process = render.call({})
    assert_includes process['args'], '-listen-addr=127.0.0.1:5432'
    assert_equal 'ManagedIdentityCredential', process['env']['AZURE_TOKEN_CREDENTIALS']
    assert_equal 'system', process['env']['PGSSLROOTCERT']
    assert_equal '/var/vcap/packages/ca-certificates/certs/ca-certificates.crt', process['env']['SSL_CERT_FILE']
    refute process['env'].key?('AZURE_CLIENT_ID')
    custom = render.call({'azure_postgres_auth_proxy.client_id' => 'pg-client-id', 'azure_postgres_auth_proxy.ca_cert' => 'pem'})
    assert_equal 'pg-client-id', custom['env']['AZURE_CLIENT_ID']
    assert_equal '/var/vcap/jobs/azure-postgres-auth-proxy/config/ca.crt', custom['env']['SSL_CERT_FILE']
    assert_raises(RuntimeError) { render.call({'azure_postgres_auth_proxy.port' => 0}) }
    assert_raises(RuntimeError) { render.call({'azure_postgres_auth_proxy.host' => '127.0.0.1'}) }
  end

  def test_initialization_only_runs_in_bootstrap_launcher
    props = {'juicefs.volume.initialize' => true}
    bootstrap = RenderContext.new('juicefs-volume', props)
    assert_includes bootstrap.render('juicefs-volume', 'mount.erb'), 'juicefs-launcher format'
    refute_includes bootstrap.render('juicefs-volume', 'pre-start.erb'), 'juicefs-launcher format'
    refute_includes RenderContext.new('juicefs-volume', props, {}, false).render('juicefs-volume', 'mount.erb'), 'juicefs-launcher format'
    refute_includes RenderContext.new('juicefs-volume').render('juicefs-volume', 'mount.erb'), 'juicefs-launcher format'
  end
end

class VolumeDriverTemplatesTest < Minitest::Test
  def driver_ctl(props = {})
    RenderContext.new('juicefs-volume-driver', props).render('juicefs-volume-driver', 'ctl.erb')
  end

  def test_driver_listens_on_the_default_loopback_port
    ctl = driver_ctl
    assert ctl.start_with?("#!/usr/bin/env bash\n"), 'shebang must be the first line'
    assert_includes ctl, 'export JUICEFS_DRIVER_ADDR="127.0.0.1:7591"'
  end

  def test_driver_listens_on_the_configured_port
    assert_includes driver_ctl('juicefs.driver.listen_port' => 7600), 'export JUICEFS_DRIVER_ADDR="127.0.0.1:7600"'
  end

  def test_driver_rejects_ports_outside_the_tcp_range
    [0, 65536, -1, '7591', 7591.5, '7591"; id; "'].each do |port|
      assert_raises(RuntimeError, "listen_port #{port.inspect}") { driver_ctl('juicefs.driver.listen_port' => port) }
    end
  end
end

class TrashAndCompressionTemplatesTest < Minitest::Test
  METADATA = {'type' => 'postgres', 'host' => 'database.internal', 'database' => 'juicefs', 'user' => 'identity', 'password' => 'secret'}
  STORAGE = {'type' => 's3', 'bucket' => 'https://objects.example.com/juicefs', 'access_key' => 'key', 'secret_key' => 'secret'}

  def render_volume(properties = {})
    props = {'juicefs.metadata' => METADATA, 'juicefs.storage' => STORAGE}.merge(properties)
    JSON.parse(RenderContext.new('juicefs-volume', props).render('juicefs-volume', 'config.json.erb'))['volume']
  end

  def render_format(properties = {})
    database = FakeLink.new({'databases.port' => 5432, 'databases.roles' => [{'name' => 'juicefs', 'password' => 'secret'}]})
    database.instances.first.address = '10.0.0.4'
    blobstore = FakeLink.new({'blobstore.hostname' => 'blobstore.internal', 'blobstore.port' => 4443, 'blobstore.admin_users' => [{'username' => 'juicefs', 'password' => 'secret'}]})
    links = {'postgres' => database, 'blobstore' => blobstore}
    JSON.parse(RenderContext.new('format-volume', properties, links).render('format-volume', 'config.json.erb'))['volume']
  end

  def test_trash_is_off_and_new_filesystems_use_lz4_by_default
    [render_volume, render_format].each do |volume|
      assert_equal 0, volume['trashDays']
      assert_equal 'lz4', volume['compression']
    end
  end

  def test_mounter_and_format_errand_render_configured_settings
    props = {'juicefs.volume.trash_days' => 7, 'juicefs.volume.compression' => 'zstd'}
    [render_volume(props), render_format(props)].each do |volume|
      assert_equal 7, volume['trashDays']
      assert_equal 'zstd', volume['compression']
    end
    assert_equal 36500, render_volume('juicefs.volume.trash_days' => 36500)['trashDays']
    assert_equal 'none', render_format('juicefs.volume.compression' => 'none')['compression']
  end

  def test_rejects_trash_days_and_compression_the_launcher_cannot_pass_to_juicefs
    [-1, 36501, '7', 1.5, true, nil].each do |days|
      assert_raises(RuntimeError, "trash_days #{days.inspect}") { render_volume('juicefs.volume.trash_days' => days) }
      assert_raises(RuntimeError, "trash_days #{days.inspect}") { render_format('juicefs.volume.trash_days' => days) }
    end
    ['gzip', 'LZ4', '', nil, 4].each do |compression|
      assert_raises(RuntimeError, "compression #{compression.inspect}") { render_volume('juicefs.volume.compression' => compression) }
      assert_raises(RuntimeError, "compression #{compression.inspect}") { render_format('juicefs.volume.compression' => compression) }
    end
  end
end

class BackgroundJobsTemplatesTest < Minitest::Test
  METADATA = {'type' => 'postgres', 'host' => 'database.internal', 'database' => 'juicefs', 'user' => 'identity', 'password' => 'secret'}
  STORAGE = {'type' => 's3', 'bucket' => 'https://objects.example.com/juicefs', 'access_key' => 'key', 'secret_key' => 'secret'}

  def render_mounter(properties = {})
    props = {'juicefs.metadata' => METADATA, 'juicefs.storage' => STORAGE}.merge(properties)
    JSON.parse(RenderContext.new('juicefs-volume', props).render('juicefs-volume', 'config.json.erb'))['volume']
  end

  def render_driver(properties = {})
    volume = FakeLink.new({'juicefs.metadata' => METADATA, 'juicefs.storage' => STORAGE, 'juicefs.volume.name' => 'volume'})
    JSON.parse(RenderContext.new('juicefs-volume-driver', properties, {'juicefs_volume' => volume}).render('juicefs-volume-driver', 'config.json.erb'))['volume']
  end

  def test_the_broker_mount_owns_background_jobs_and_cell_mounts_do_not
    assert_equal false, render_mounter['noBGJob']
    assert_equal true, render_driver['noBGJob']
  end

  def test_each_mount_can_be_switched
    assert_equal true, render_mounter('juicefs.volume.background_jobs' => false)['noBGJob']
    assert_equal false, render_driver('juicefs.driver.background_jobs' => true)['noBGJob']
  end

  def test_rejects_values_that_are_not_booleans
    ['true', 'false', 1, 0, nil, ''].each do |value|
      assert_raises(RuntimeError, "volume #{value.inspect}") { render_mounter('juicefs.volume.background_jobs' => value) }
      assert_raises(RuntimeError, "driver #{value.inspect}") { render_driver('juicefs.driver.background_jobs' => value) }
    end
  end
end
